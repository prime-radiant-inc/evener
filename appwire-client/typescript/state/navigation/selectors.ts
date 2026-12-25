// The navigation selectors the web app reads a navigation store's state
// through (native has no `createNavigationStore` and adopts none of these
// yet, but could if it ever gains one): the manifest's launch sources,
// section rows with their remaining count and next offset, whether a section
// may ask for another page, the pin-section summaries, the project catalog,
// and a session summary found by ref. Pure
// over NavigationStoreState - no store handle, no host API - so an app
// passes whichever instance's state it holds, and a selector that memoizes
// for one host's render loop stays in that host.
import { compactDuration, durationParts, parseTimestampMs } from "../../displayFormat";
import type {
  NavigationPinSectionCatalog,
  NavigationProjectSummary,
  NavigationSessionSummary,
  Source,
} from "../../types.gen";
import type { NavigationStoreState } from "./store";
import {
  canonicalResourceKey,
  isNavigationUnavailable,
  keyID,
  navigationRootContainerKey,
  nextNavigationOffset,
  type ProjectSortKey,
  projectAddress,
  projectDisplayKey,
  type ResourceKey,
  type ResourceState,
} from "./types";

/** Relative display age for a session's updated_at, mirroring the rail's
 * long-standing row contract (now/m/h/d).
 *
 * The instant it measures against is an argument, not an ambient read: a
 * caller that renders a live label must pass a ticking `now`, or the label
 * freezes at whatever the adapter observed when the summary last changed -
 * an idle session never changes, so it would sit at "now" until a refresh.
 * The default keeps every snapshot caller (and the package's own tests)
 * unchanged. */
export function relativeAge(updatedAt?: string, now: number = Date.now()): string | undefined {
  if (!updatedAt) return undefined;
  const timestamp = Date.parse(updatedAt);
  if (!Number.isFinite(timestamp)) return undefined;
  const { count, unit } = durationParts(now - timestamp);
  return unit === "second" ? "now" : `${count}${unit[0]}`;
}

function normalizedRootCount(resource: ResourceState, slot: string): number | undefined {
  const normalized = resource.normalized;
  if (!normalized) return undefined;
  return normalized.graph.containers.get(navigationRootContainerKey(resource.key, slot))?.children.length ?? 0;
}
export const selectAttentionSummary = (s: NavigationStoreState) => s.attention.summary;
/** The manifest's configured launch sources (Component 06a). Empty until the
 * manifest loads, so a consumer can render across-host affordances only when a
 * remote host actually exists - the single-host UI stays untouched. */
const NO_SOURCES: Source[] = [];
export function selectSources(state: NavigationStoreState): Source[] {
  // A stable empty array, NOT a fresh `[]`: this selector is read through
  // useSyncExternalStore, whose snapshot identity must not change on every
  // call or the store's subscribers re-render forever.
  //
  // Only a SETTLED manifest may name launch sources. A resource keeps its last
  // snapshot while loading, re-validating (`stale`), or after a failed read,
  // and for an invalidation/reconnect that snapshot can list a host the fresh
  // manifest has since removed or taken offline. Exposing it would let a
  // consumer treat an outdated host as launchable - the picker would offer it
  // and the form could submit to it - instead of falling back to local. This
  // mirrors the store's settledness contract for normalized reads
  // (`settledPresence` also refuses a stale resource). A consumer that must not
  // lose a persisted choice while the manifest is in flight (the spawn draft)
  // retains its own value rather than reading this empty list as a fallback.
  const manifest = state.manifest;
  if (!manifest || manifest.loading || manifest.stale || manifest.error) return NO_SOURCES;
  return manifest.data?.sources ?? NO_SOURCES;
}
/** The same manifest sources, for DISPLAY only: the last-known list, whether
 * or not the read that produced it is still authoritative. A resource keeps its
 * last snapshot while loading, re-validating (`stale`), or after a failed read,
 * and a display consumer that withheld it would make the host picker disappear
 * and every remote row's offline badge flip to ONLINE for the length of the
 * refresh - the retained list is the best available description of what the
 * reader is looking at (Component 06b review, round nine).
 *
 * Only display reads this. Which host a launch may actually use is decided by
 * selectSources' settled list, so a host the fresh manifest has since removed
 * is never launchable merely because the UI still shows it. */
export function selectDisplaySources(state: NavigationStoreState): Source[] {
  return state.manifest?.data?.sources ?? NO_SOURCES;
}
const selectResource = (key: ResourceKey) => {
  const resourceKey = canonicalResourceKey(key);
  return (s: NavigationStoreState) => s.resources.get(keyID(resourceKey));
};
export const selectProjectResource = (projectKey: string, sortKey?: ProjectSortKey) => (s: NavigationStoreState) =>
  s.resources.get(keyID({ kind: "project", ...projectAddress(projectKey), sortKey }));
export const selectProjectPage =
  (projectKey: string, tier: "current" | "recent" | "archived", offset = 0, limit = 50, sortKey?: ProjectSortKey) =>
  (s: NavigationStoreState) =>
    s.resources.get(
      keyID({
        kind: "project_page",
        ...projectAddress(projectKey),
        tier,
        offset,
        limit,
        ...(sortKey === "lastActivity" ? { sortKey } : {}),
      }),
    );
export const selectLocation = (ref: string) => selectResource({ kind: "location", ref });
function selectSectionRows(section: "live" | "needs_you", state: NavigationStoreState): NavigationSessionSummary[] {
  return loadedSectionRows(state, (key) => key.kind === "section" && key.section === section);
}
export function selectNeedsYouRows(state: NavigationStoreState): NavigationSessionSummary[] {
  return selectSectionRows("needs_you", state);
}
/** How many sessions the header and drawer badges announce as needing the
 * reader.
 *
 * Only evidence from the current generation may name a count. A generation
 * change carries the previous manifest over with loadedRevision null (as
 * provisionalForGeneration and the revalidator's resetGeneration both do), and
 * a failed read keeps its data behind an error, so either one would announce
 * the previous generation's queue for as long as the unsettled state lasts.
 * An ordinary refresh within one generation keeps loadedRevision, so its count
 * stands rather than blinking to zero.
 *
 * The loaded rows follow the same rule for the same reason: a page the previous
 * generation carried over has loadedRevision null, and a page whose re-read
 * failed carries an error. Either would announce that replaced queue. A
 * same-generation page keeps its loadedRevision, so it still answers. */
export function selectNeedsYouCount(state: NavigationStoreState): number {
  const manifest = state.manifest;
  if (manifest && manifest.loadedRevision !== null && manifest.error === null) {
    return manifest.data?.sections.needs_you.count ?? selectNeedsYouRows(state).length;
  }
  return loadedSectionRows(
    state,
    (key) => key.kind === "section" && key.section === "needs_you",
    (resource) => resource.loadedRevision !== null && resource.error === null,
  ).length;
}
function sectionPages(section: "live" | "needs_you", state: NavigationStoreState): ResourceState[] {
  return [...state.resources.values()].filter(
    (resource) => resource.key.kind === "section" && resource.key.section === section,
  );
}
function visibleSectionPages(section: "live" | "needs_you", state: NavigationStoreState): ResourceState[] {
  return sectionPages(section, state).filter((resource) => state.visibleResourceKeys.has(keyID(resource.key)));
}
/** Whether a navigation section may ask for another page.
 *
 * A settled page owns completion: once a visible page has answered and is
 * neither loading nor re-validating, the section's own reported `remaining`
 * decides. An answer with no data is a settled tombstone, not an absent page,
 * so it owns completion too. Visibility scopes that answer because a hidden
 * live page belongs to a background lease, not to the reader; a needs-you page
 * is always the reader's. The manifest count refreshes on its own schedule and
 * can lag a queue that has drained, so it may only justify demand before any
 * page has settled. A failed page keeps demand of its own, even while the
 * reader cannot see it, and so does a positive remaining count.
 *
 * Before any manifest has reported a count, nothing says the section is
 * empty, so the rule answers demand. The needs-you controller's pre-manifest
 * bootstrap relies on that; callers that wait for a count keep their own
 * manifest-presence gate.
 */
export function selectSectionCanDemand(section: "live" | "needs_you", state: NavigationStoreState): boolean {
  const pages = sectionPages(section, state);
  if (pages.some((page) => page.error !== null)) return true;
  if (selectSectionRemaining(section, state) > 0) return true;
  const settled = pages.some((page) => !page.loading && !page.stale && state.visibleResourceKeys.has(keyID(page.key)));
  if (settled) return false;
  const count = state.manifest?.data?.sections[section].count;
  return count === undefined || count > selectSectionRows(section, state).length;
}
export function selectSectionRemaining(section: "live" | "needs_you", state: NavigationStoreState): number {
  const pages = visibleSectionPages(section, state).filter((resource) => resource.data !== null);
  const last = pages
    .sort((a, b) =>
      a.key.kind === "section" && b.key.kind === "section"
        ? a.key.offset - b.key.offset || a.key.limit - b.key.limit
        : 0,
    )
    .at(-1);
  return (last?.data as { remaining?: number } | null)?.remaining ?? 0;
}
export function selectNextSectionOffset(section: "live" | "needs_you", state: NavigationStoreState): number {
  const pages = visibleSectionPages(section, state);
  const last = pages
    .sort((a, b) =>
      a.key.kind === "section" && b.key.kind === "section"
        ? a.key.offset - b.key.offset || a.key.limit - b.key.limit
        : 0,
    )
    .at(-1);
  if (last?.key.kind !== "section") return 0;
  const returned =
    normalizedRootCount(last, "sessions") ??
    (last.data as { sessions?: NavigationSessionSummary[] } | null)?.sessions?.length ??
    0;
  return nextNavigationOffset(last.key.offset, returned);
}
export function selectLiveRows(state: NavigationStoreState): NavigationSessionSummary[] {
  return selectSectionRows("live", state);
}
function loadedSectionRows(
  state: NavigationStoreState,
  predicate: (key: Extract<ResourceKey, { kind: "section" | "pin_section" }>) => boolean,
  scope: (resource: ResourceState) => boolean = () => true,
): NavigationSessionSummary[] {
  const pages: Array<{ offset: number; limit: number; sessions: NavigationSessionSummary[] }> = [];
  for (const resource of state.resources.values()) {
    if (
      (resource.key.kind !== "section" && resource.key.kind !== "pin_section") ||
      !predicate(resource.key) ||
      !scope(resource) ||
      !state.visibleResourceKeys.has(keyID(resource.key)) ||
      resource.data === null
    )
      continue;
    pages.push({
      offset: resource.key.offset,
      limit: resource.key.limit,
      sessions: (resource as ResourceState<{ sessions: NavigationSessionSummary[] }>).data?.sessions ?? [],
    });
  }
  const seen = new Set<string>();
  return pages
    .sort((a, b) => a.offset - b.offset || a.limit - b.limit)
    .flatMap((page) => page.sessions.filter((session) => !seen.has(session.ref) && seen.add(session.ref)));
}
export function selectGlobalRows(state: NavigationStoreState): NavigationSessionSummary[] {
  return [...selectLiveRows(state), ...selectNeedsYouRows(state)];
}
export interface NavigationPinSectionSummary {
  id: string;
  name: string;
  member_count: number;
}
interface LoadedPinSection extends NavigationPinSectionSummary {
  sessions: NavigationSessionSummary[];
}
export function selectPinSectionSummaries(state: NavigationStoreState): NavigationPinSectionSummary[] {
  const descriptors = [...state.resources.values()]
    .filter((resource) => resource.key.kind === "pin_catalog" && resource.data !== null)
    .sort((a, b) => {
      const left = a.key.kind === "pin_catalog" ? a.key.offset : 0;
      const right = b.key.kind === "pin_catalog" ? b.key.offset : 0;
      return left - right;
    })
    .flatMap((resource) => {
      const data = resource.data as { pin_sections?: Array<{ id: string; name: string; count: number }> } | null;
      return data?.pin_sections ?? [];
    });
  const seen = new Set<string>();
  return descriptors.flatMap((descriptor) => {
    if (seen.has(descriptor.id)) return [];
    seen.add(descriptor.id);
    return [{ id: descriptor.id, name: descriptor.name, member_count: descriptor.count }];
  });
}
/** Every pin section the hub lists, or null while the loaded catalog cannot say:
 * a page is missing, failed or awaiting a newer read, or the pages come from
 * different revisions, between which a section can move from one to another. */
export function selectListedPinSectionIDs(state: NavigationStoreState): ReadonlySet<string> | null {
  const pages = [...state.resources.values()].filter((resource) => resource.key.kind === "pin_catalog");
  const listed = new Set<string>();
  let first: ResourceState | undefined;
  let offset = 0;
  while (true) {
    const page = pages.find(
      ({ key, stale, data }) => key.kind === "pin_catalog" && key.offset === offset && !stale && data !== null,
    );
    if (!page) return null;
    first ??= page;
    if (page.generationID !== first.generationID || page.loadedRevision !== first.loadedRevision) return null;
    const data = page.data as NavigationPinSectionCatalog;
    for (const section of data.pin_sections) listed.add(section.id);
    if (data.remaining === 0) return listed;
    if (data.pin_sections.length === 0) return null;
    offset = nextNavigationOffset(offset, data.pin_sections.length);
  }
}
export function selectPinSections(state: NavigationStoreState): LoadedPinSection[] {
  return selectPinSectionSummaries(state).map((section) => ({
    ...section,
    sessions: loadedSectionRows(state, (key) => key.kind === "pin_section" && key.sectionId === section.id),
  }));
}
/** The catalog's projects in catalog order then offset. The core's boot
 * fan-out reads this to decide which expanded projects hydrate first, so the
 * order is deterministic and independent of the resource map's insertion
 * order. */
export function selectProjectSummaries(state: NavigationStoreState): NavigationProjectSummary[] {
  const catalogOrder = { projects: 0, archived_projects: 1, test_runs: 2 } as const;
  const pages = [...state.resources.values()]
    .filter((resource) => resource.key.kind === "catalog" && resource.data !== null)
    .sort((a, b) => {
      if (a.key.kind !== "catalog" || b.key.kind !== "catalog") return 0;
      return catalogOrder[a.key.catalog] - catalogOrder[b.key.catalog] || a.key.offset - b.key.offset;
    });
  const projects: NavigationProjectSummary[] = [];
  for (const page of pages) {
    if (page.key.kind !== "catalog") continue;
    const data = page.data as { projects?: NavigationProjectSummary[] } | null;
    for (const project of data?.projects ?? []) {
      const key = projectDisplayKey(project.key, page.key.catalog);
      projects.push(key === project.key ? project : { ...project, key });
    }
  }
  return projects;
}
export const selectExpanded = (projectKey: string) => (s: NavigationStoreState) =>
  s.expanded.get(projectKey) ?? selectProjectSummaries(s).find((p) => p.key === projectKey)?.default_expanded ?? false;
export function selectSessionSummary(ref: string, state: NavigationStoreState): NavigationSessionSummary | null {
  const walk = (xs: NavigationSessionSummary[]): NavigationSessionSummary | null => {
    for (const x of xs) {
      if (x.ref === ref) return x;
      const y = walk(x.children);
      if (y) return y;
    }
    return null;
  };
  const rows = [...selectGlobalRows(state), ...selectPinSections(state).flatMap((section) => section.sessions)];
  for (const resource of state.resources.values()) {
    if (resource.key.kind === "project_page") {
      const data = resource.data as { sessions?: NavigationSessionSummary[] } | null;
      if (data?.sessions) rows.push(...data.sessions);
    }
    if (resource.key.kind === "project") {
      const data = resource.data as {
        current?: { sessions?: NavigationSessionSummary[] };
        recent?: { sessions?: NavigationSessionSummary[] };
        archived?: { sessions?: NavigationSessionSummary[] };
      } | null;
      for (const tier of [data?.current, data?.recent, data?.archived]) if (tier?.sessions) rows.push(...tier.sessions);
    }
    if (resource.key.kind === "location") {
      const data = resource.data as { session?: NavigationSessionSummary } | null;
      if (!isNavigationUnavailable(resource.error) && data?.session) rows.push(data.session);
    }
  }
  return walk(rows);
}
export const findSessionNode = selectSessionSummary;

/** How long until a call waiting out a provider usage limit resumes by
 * itself, given the instant it resumes and the current time; null when it is
 * not waiting: no instant was named, or that instant has passed and the wait
 * no longer stands (the wake that ended it, or a read showing no wait).
 * While the wait still stands past its instant — a delegate held at the
 * reset while every execution slot is occupied — the caller reads
 * quotaWaitState for the pending rendering instead of this countdown-only
 * view.
 *
 * One rule for both holders of the instant: a navigation row's failure
 * (`resumes_at`, an ISO string) and a thread read's ThreadModel
 * (`quotaResumesAt`, the same instant already converted). Neither parses the
 * other's shape. */
export function quotaResumeRemainingMs(resumesAt: string | undefined, nowMs: number): number | null {
  const state = quotaWaitState(resumesAt, nowMs);
  return state?.phase === "counting" ? state.remainingMs : null;
}

/** A recorded quota wait's phase, tri-state by the presence of the deadline:
 * counting while the instant is still ahead, pending once it has passed and
 * only the daemon can end the wait (the wake, a turn boundary, or a read
 * showing no wait). Null only when no instant is recorded at all — the
 * countdown and the pending rendering share one lifetime, so neither may
 * resurrect a wait the daemon already ended, and a deadline that has passed
 * can never be outrun by a later-arriving message's own runway.
 */
export type QuotaWaitState = { phase: "counting"; remainingMs: number } | { phase: "pending" };

export function quotaWaitState(resumesAt: string | undefined, nowMs: number): QuotaWaitState | null {
  const parsed = parseTimestampMs(resumesAt);
  if (parsed === undefined) return null;
  if (parsed <= nowMs) return { phase: "pending" };
  return { phase: "counting", remainingMs: parsed - nowMs };
}

/** quotaResumeRemainingMs for a navigation row: the summary rides a working
 * row because the waiting session is working. */
export function quotaWaitRemainingMs(session: NavigationSessionSummary, nowMs: number): number | null {
  return quotaResumeRemainingMs(session.failure?.resumes_at, nowMs);
}

/** The status words of a session waiting out a usage limit, for every list
 * that shows one: the wait is a failure the session recovers from by
 * itself, so the words say when instead of what went wrong. */
export function waitingForQuotaText(remainingMs: number): string {
  return `Waiting for quota · resumes in ${compactDuration(remainingMs)}`;
}

/** The same wait's words once its reset instant has passed and the daemon
 * still holds the wait — the retry is owed to the call, not to the clock,
 * and may queue for an execution slot behind other drives. Crossing the
 * reset changes the promise, never the wait itself. The pending state leads
 * because the rail row truncates from the end at its 200px XL width; the
 * pane and hover card show the full sentence. */
export function passedQuotaResetText(): string {
  return "Retry pending · quota reset passed";
}

/** The subagent counts a row's tally chip shows, or null when there is
 * nothing to show. Only a live root carries a tally (past and archived roots
 * show none), and done subagents are history, so a tally with nothing running
 * or failed shows nothing. */
export function subagentTallyToShow(session: NavigationSessionSummary): { running: number; failed: number } | null {
  const tally = session.subagents;
  if (!session.live || !tally || (tally.running === 0 && tally.failed === 0)) return null;
  return { running: tally.running, failed: tally.failed };
}

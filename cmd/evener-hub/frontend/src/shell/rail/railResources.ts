import type { NavigationCatalogs, NavigationProjectSummary, NavigationSessionSummary } from "@evener/appwire-client";
import { errorText } from "@evener/appwire-client";
import {
  hubTime,
  keyID,
  type NormalizedResource,
  navigationOwnedContainerKey,
  navigationRootContainerKey,
  nextNavigationOffset,
  type ProjectSortKey,
  projectAddress,
  projectDisplayKey,
  type ResourceKey,
  type ResourceState,
} from "@evener/appwire-client/state/navigation";
import { type ArchivedList, archivedListKey } from "../../stores/archivedList";
import { selectPinSections, selectRailModel } from "../../stores/navigation/selectors";
import type { navigationStore } from "../../stores/navigation/store";
import type { ProjectSessionOrderPref } from "../../stores/prefs";
import type { RailProject, RailSession, TreeTier } from "./railNodes";
import type { RailResources } from "./railPending";

type CatalogKind = keyof NavigationCatalogs;
const sessionModelCache = new WeakMap<object, Map<string, RailSession>>();
type ProjectPageDependency = Readonly<{
  id: string;
  tier: "current" | "recent" | "archived";
  graph: object;
}>;
type ProjectModelCacheEntry = Readonly<{
  root: object;
  pages: readonly ProjectPageDependency[];
  order: ProjectSessionOrderPref;
  result: RailProject;
}>;
const projectModelCache = new WeakMap<object, ProjectModelCacheEntry>();
const summaryProjectCache = new WeakMap<object, { loaded: boolean; error: string | undefined; result: RailProject }>();
const archivedProjectModelCache = new WeakMap<object, RailProject>();

// A resource the store decoded from a snapshot or delta. The store attaches the
// graph to every resource it publishes with data, so the rail reads nothing
// else.
type GraphResource = ResourceState & { normalized: NormalizedResource };
function isGraphResource(resource: ResourceState): resource is GraphResource {
  return resource.normalized !== undefined;
}

function summarySession(
  summary: NavigationSessionSummary,
  scope: string,
  tier?: string,
  pinSectionID?: string,
  projectKey?: string,
): RailSession {
  const context = `${scope}\0${tier ?? ""}\0${pinSectionID ?? ""}\0${projectKey ?? ""}`;
  const cached = sessionModelCache.get(summary as object)?.get(context);
  if (cached) return cached;
  const result = {
    ...summary,
    row_id: `navigation:${scope}:${summary.ref}`,
    tier,
    pin_section_id: pinSectionID,
    project_key: projectKey,
    // Archived lists retain separate fork-original conversations. Delegate
    // activity belongs to the scoped activity owner, not navigation rows.
    children:
      tier === "archived"
        ? summary.children
            .filter((child) => child.kind === "fork")
            .map((child) => summarySession(child, scope, tier, pinSectionID, projectKey))
        : [],
  };
  let entries = sessionModelCache.get(summary as object);
  if (!entries) {
    entries = new Map();
    sessionModelCache.set(summary as object, entries);
  }
  entries.set(context, result);
  return result;
}
function sessions(
  summaries: readonly NavigationSessionSummary[],
  scope: string,
  tier?: string,
  pinSectionID?: string,
  projectKey?: string,
): RailSession[] {
  return summaries.map((summary) => summarySession(summary, scope, tier, pinSectionID, projectKey));
}
function dedupeSessions(rows: readonly RailSession[]): RailSession[] {
  const seen = new Set<string>();
  return rows.filter((row) => {
    if (seen.has(row.ref)) return false;
    seen.add(row.ref);
    return true;
  });
}
export function resourceState(
  state: ReturnType<typeof navigationStore.getState>,
  key: ResourceKey,
): ResourceState | undefined {
  return state.resources.get(keyID(key));
}
export function resourceData<T>(state: ReturnType<typeof navigationStore.getState>, key: ResourceKey): T | null {
  const resource = resourceState(state, key);
  if (resource?.normalized?.presence === "gone") return null;
  return (resource?.data as T | undefined) ?? null;
}
function returnedRootRows(resource: GraphResource, slot: string): number {
  return resource.normalized.graph.containers.get(navigationRootContainerKey(resource.key, slot))?.children.length ?? 0;
}
// The tiers a project resource serves rows for. Archived rows come from the
// project's archived list (withArchivedList), not from navigation.
const PROJECT_TIERS = ["current", "recent"] as const;
/** The canonical form of an order in a resource key: only recent activity is
 * distinct, so the default is the absence of a sort key. */
function canonicalSortKey(sortKey: ProjectSortKey | "" | undefined): ProjectSortKey | "" {
  return sortKey === "lastActivity" ? "lastActivity" : "";
}
type ProjectPage = GraphResource & { key: Extract<ResourceKey, { kind: "project_page" }> };
type ProjectPages = ReadonlyMap<string, readonly ProjectPage[]>;
function isProjectPage(state: ResourceState): state is ProjectPage {
  return (
    state.key.kind === "project_page" &&
    state.data !== null &&
    isGraphResource(state) &&
    state.normalized.presence !== "gone"
  );
}
function projectPagesByKey(resources: ReadonlyMap<string, ResourceState>): ProjectPages {
  const pages = new Map<string, ProjectPage[]>();
  for (const state of resources.values()) {
    if (!isProjectPage(state)) continue;
    const key = projectDisplayKey(state.key.projectKey, state.key.catalog);
    const group = pages.get(key);
    if (group) group.push(state);
    else pages.set(key, [state]);
  }
  return pages;
}
function projectPageStates(pages: readonly ProjectPage[], order: ProjectSortKey | ""): ProjectPage[] {
  const tierOrder = { current: 0, recent: 1, archived: 2 } as const;
  return pages
    .filter((state) => (state.key.sortKey ?? "") === order)
    .sort(
      (a, b) =>
        tierOrder[a.key.tier] - tierOrder[b.key.tier] ||
        a.key.offset - b.key.offset ||
        a.key.limit - b.key.limit ||
        keyID(a.key).localeCompare(keyID(b.key)),
    );
}
function projectPageDependencies(states: readonly GraphResource[]): ProjectPageDependency[] {
  return states.flatMap((state) => {
    if (state.key.kind !== "project_page") return [];
    return [{ id: keyID(state.key), tier: state.key.tier, graph: state.normalized.graph as object }];
  });
}

function sessionOrderStamp(row: RailSession, mode: ProjectSessionOrderPref): number | undefined {
  // Recent activity measures a row by when it was last worked on, and falls
  // back to its creation time when the hub sent no update time; newest-created
  // order is the mirror image. A hub that predates creation times keeps its
  // rows ordered by whatever stamp it does send.
  const stamp =
    mode === "lastActivity"
      ? (hubTime(row.updated_at) ?? hubTime(row.created_at))
      : (hubTime(row.created_at) ?? hubTime(row.updated_at));
  return stamp ?? undefined;
}
/** The created-at stamp the hub breaks equal activity ties with. */
function createdOrderStamp(row: RailSession): number | undefined {
  return hubTime(row.created_at) ?? hubTime(row.updated_at) ?? undefined;
}
/** Newest first, with rows that carry no readable stamp last. */
function newestFirst(a: number | undefined, b: number | undefined): number {
  if (a === b) return 0;
  if (a === undefined) return 1;
  if (b === undefined) return -1;
  return b - a;
}

/** Orders a project's joined Current and Recent rows under the reader's
 * chosen order, matching the hub's project session comparator. */
export function compareProjectSessions(
  a: RailSession,
  b: RailSession,
  mode: ProjectSessionOrderPref = "createdAt",
): number {
  // The hub compares the chosen stamp, then newest creation, then the title,
  // then the id (hubcore.ProjectSessionOrderLess). Rows that carry no readable
  // stamp form one class at the end; two of them keep their input order, and
  // treating a row with one timestamped neighbour as equal to both would make
  // the comparator non-transitive.
  const at = sessionOrderStamp(a, mode);
  const bt = sessionOrderStamp(b, mode);
  if (at === undefined && bt === undefined) return 0;
  const stamp = newestFirst(at, bt);
  if (stamp !== 0) return stamp;
  const created = newestFirst(createdOrderStamp(a), createdOrderStamp(b));
  if (created !== 0) return created;
  const foldedTitle = a.title.localeCompare(b.title, undefined, { sensitivity: "base" });
  if (foldedTitle !== 0) return foldedTitle;
  if (a.title !== b.title) return a.title < b.title ? -1 : 1;
  return a.row_id.localeCompare(b.row_id);
}

/** Holds each project's last rendered rows while a row's own dialog is open: a
 * refreshed root can re-rank a row out of the loaded set, and unmounting that
 * row would close the dialog the reader is typing in. Rows the new read
 * dropped join the end of the list until the dialog closes. */
export function holdProjectRows(previous: readonly RailProject[], current: readonly RailProject[]): RailProject[] {
  return current.map((project) => {
    const before = previous.find((candidate) => candidate.key === project.key);
    if (!before) return project;
    const present = new Set(project.sessions.map((session) => session.ref));
    const dropped = before.sessions.filter((session) => !present.has(session.ref));
    return dropped.length === 0 ? project : { ...project, sessions: dedupeSessions([...project.sessions, ...dropped]) };
  });
}

/** The order a project read asks the hub for, or "" for the default order.
 * The reader's recent-activity choice only reaches the wire when the connected
 * hub advertises it: an older hub refuses an unknown sortKey, while the rail's
 * own ordering still applies locally. */
export function projectWireSortKey(
  order: ProjectSessionOrderPref,
  hubSupportsProjectSort: boolean,
): ProjectSortKey | "" {
  return hubSupportsProjectSort && order === "lastActivity" ? "lastActivity" : "";
}
function sameProjectPageDependencies(
  left: readonly ProjectPageDependency[],
  right: readonly ProjectPageDependency[],
): boolean {
  return (
    left.length === right.length &&
    left.every(
      (dependency, index) =>
        dependency.id === right[index]?.id &&
        dependency.tier === right[index]?.tier &&
        dependency.graph === right[index]?.graph,
    )
  );
}
function cachedProject(
  summary: NavigationProjectSummary,
  root: object,
  pages: readonly ProjectPageDependency[],
  order: ProjectSessionOrderPref,
): RailProject | undefined {
  const cached = projectModelCache.get(summary as object);
  return cached?.root === root && cached.order === order && sameProjectPageDependencies(cached.pages, pages)
    ? cached.result
    : undefined;
}
function cacheProject(
  summary: NavigationProjectSummary,
  root: object,
  pages: readonly ProjectPageDependency[],
  order: ProjectSessionOrderPref,
  result: RailProject,
): RailProject {
  projectModelCache.set(summary as object, { root, pages, order, result });
  return result;
}
interface LoadedSection {
  sessions: RailSession[];
  remaining: number;
  offset: number;
  limit: number;
}
function loadedSection(
  state: ReturnType<typeof navigationStore.getState>,
  section: "live" | "needs_you",
): LoadedSection {
  const pages = [...state.resources.values()]
    .filter(
      (resource): resource is GraphResource =>
        resource.key.kind === "section" &&
        resource.key.section === section &&
        resource.data !== null &&
        isGraphResource(resource) &&
        state.visibleResourceKeys.has(keyID(resource.key)),
    )
    .sort((a, b) =>
      a.key.kind === "section" && b.key.kind === "section"
        ? a.key.offset - b.key.offset || a.key.limit - b.key.limit
        : 0,
    );
  const seen = new Set<string>();
  const rows = pages.flatMap((resource) =>
    graphSessionsForResource(resource).filter((session) => {
      if (seen.has(session.ref)) return false;
      seen.add(session.ref);
      return true;
    }),
  );
  const last = pages.at(-1);
  const data = last?.data as { remaining?: number } | null;
  const pageKey = last?.key.kind === "section" ? last.key : { offset: 0, limit: 50 };
  return {
    sessions: rows,
    remaining: data?.remaining ?? 0,
    offset: nextNavigationOffset(pageKey.offset, last ? returnedRootRows(last, "sessions") : 0),
    limit: pageKey.limit,
  };
}
// The row a project shows when its graph has no rows to offer: the catalog
// summary alone. `loaded` is whether a root read has settled, and `rootError`
// the failure to retry from.
function projectFromSummary(
  summary: NavigationProjectSummary,
  displayKey: string,
  loaded: boolean,
  rootError: string | undefined,
): RailProject {
  const cached = summaryProjectCache.get(summary as object);
  if (cached && cached.loaded === loaded && cached.error === rootError) return cached.result;
  const result = {
    ...summary,
    key: displayKey,
    loaded,
    resourceError: rootError,
    nextOffsets: { current: 0, recent: 0 },
    sessions: [],
    more_current: summary.more_current ?? 0,
    more_recent: summary.more_recent ?? 0,
  };
  summaryProjectCache.set(summary as object, { loaded, error: rootError, result });
  return result;
}
function graphSessionsForResource(resource: GraphResource): RailSession[] {
  const normalized = resource.normalized;
  const model = selectRailModel(normalized);
  const root = normalized.graph.containers.get(navigationRootContainerKey(resource.key, "sessions"));
  return (root?.children ?? []).flatMap((entityKey) => {
    const session = model.sessions.get(entityKey);
    return session ? [session] : [];
  });
}
function projectFromGraph(
  summary: NavigationProjectSummary,
  displayKey: string,
  resource: GraphResource,
  pages: ProjectPages,
  order: ProjectSessionOrderPref,
): RailProject | null {
  const normalized = resource.normalized;
  if (normalized.presence === "gone") return null;
  const rootSortKey = resource.key.kind === "project" ? canonicalSortKey(resource.key.sortKey) : "";
  const allPageStates = projectPageStates(pages.get(displayKey) ?? [], rootSortKey);
  const pageDependencies = projectPageDependencies(allPageStates);
  const cached = cachedProject(summary, normalized.graph as object, pageDependencies, order);
  if (cached) return cached;
  const projectEntity = [...normalized.graph.entities.values()].find(
    (entity) =>
      entity.kind === "project" &&
      entity.value !== null &&
      typeof entity.value === "object" &&
      (entity.value as Record<string, unknown>).key === summary.key,
  );
  if (!projectEntity) return null;
  const metadata = normalized.graph.metadata;
  const all: RailSession[] = [];
  const more: Partial<Record<"current" | "recent", number>> = {};
  const nextOffsets: Partial<Record<"current" | "recent" | "archived", number>> = {};
  for (const tier of PROJECT_TIERS) {
    const container = normalized.graph.containers.get(navigationOwnedContainerKey(projectEntity.key, tier));
    const rootSessions = (container?.children ?? []).flatMap((entityKey) => {
      const session = selectRailModel(normalized).sessions.get(entityKey);
      return session ? [session] : [];
    });
    const pageStates = allPageStates.filter((page) => page.key.tier === tier);
    const seen = new Set(rootSessions.map((session) => session.ref));
    const sessions = [...rootSessions];
    for (const page of pageStates) {
      for (const session of graphSessionsForResource(page)) {
        if (seen.has(session.ref)) continue;
        seen.add(session.ref);
        sessions.push(session);
      }
    }
    all.push(...sessions);
    const lastPage = pageStates.at(-1);
    nextOffsets[tier] =
      lastPage?.key.kind === "project_page"
        ? nextNavigationOffset(lastPage.key.offset, returnedRootRows(lastPage, "sessions"))
        : (container?.children.length ?? 0);
    const pageRemaining = pageStates.at(-1)?.data as { remaining?: number } | undefined;
    const metadataRemaining = metadata[`${tier}_remaining`];
    more[tier] = pageRemaining?.remaining ?? (typeof metadataRemaining === "number" ? metadataRemaining : 0);
  }
  all.sort((a, b) => compareProjectSessions(a, b, order));
  return cacheProject(summary, normalized.graph as object, pageDependencies, order, {
    ...summary,
    key: displayKey,
    loaded: true,
    sessions: all,
    nextOffsets,
    more_current: more.current,
    more_recent: more.recent,
  });
}
function asArchivedProject(project: RailProject): RailProject {
  if (project.is_archived === true) return project;
  const cached = archivedProjectModelCache.get(project as object);
  if (cached) return cached;
  const archived = { ...project, is_archived: true };
  archivedProjectModelCache.set(project as object, archived);
  return archived;
}
// withArchivedList adds a project's loaded archived rows, from its archived
// list, to the rows navigation served, and leaves more_archived as the archived
// rows not loaded yet. The summary's more_archived is the whole archived count;
// once the list has loaded, its own total is the fresher count. Cached per
// built project and list entry so an unchanged pair keeps one identity.
const archivedListProjectCache = new WeakMap<object, { list: ArchivedList | undefined; result: RailProject }>();
function withArchivedList(project: RailProject, catalog: CatalogKind, list: ArchivedList | undefined): RailProject {
  const cached = archivedListProjectCache.get(project);
  if (cached && cached.list === list) return cached.result;
  const { projectKey } = projectAddress(project.key);
  const rows = list ? sessions(list.rows, `project:${project.key}:archived`, "archived", undefined, projectKey) : [];
  const summaryTotal = project.more_archived ?? 0;
  const total = list?.loaded ? list.total : summaryTotal;
  const result = {
    ...project,
    catalog,
    archived_total: summaryTotal,
    // A session unarchived moments ago can be in navigation's rows and still
    // in the list until the list refreshes.
    sessions: dedupeSessions([...project.sessions, ...rows]),
    more_archived: Math.max(0, total - rows.length),
  };
  archivedListProjectCache.set(project, { list, result });
  return result;
}
export function allRailProjects(resources: RailResources): RailProject[] {
  return [...resources.projects, ...resources.archivedProjects];
}
export function withArchivedLists(
  resources: RailResources,
  lists: Readonly<Record<string, ArchivedList>>,
): RailResources {
  const apply = (projects: readonly RailProject[], catalog: CatalogKind) =>
    projects.map((project) => {
      // A project merged out of the legacy test_runs catalog keeps that
      // source catalog for its archived-list reads.
      const source = project.catalog ?? catalog;
      return withArchivedList(project, source, lists[archivedListKey(source, projectAddress(project.key).projectKey)]);
    });
  return {
    ...resources,
    projects: apply(resources.projects, "projects"),
    archivedProjects: apply(resources.archivedProjects, "archived_projects"),
  };
}
/** The root resource a project is read under: the default key, or the
 * recent-activity key when that order is in effect. */
export function projectRootKey(projectKey: string, sortKey: ProjectSortKey | ""): ResourceKey {
  return { kind: "project", ...projectAddress(projectKey), ...(sortKey === "lastActivity" ? { sortKey } : {}) };
}
/** The resource id a project root is stored under for `sortKey`. */
export function projectRootKeyID(projectKey: string, sortKey: ProjectSortKey | ""): string {
  return keyID(projectRootKey(projectKey, sortKey));
}
/** The order the project's rendered root was read under: the preferred order
 * once its root has answered, otherwise the default root the rail fell back
 * to. Pages and overflow requests continue that root, never the other one. */
export function projectRootOrder(
  state: ReturnType<typeof navigationStore.getState>,
  projectKey: string,
  wireSortKey: ProjectSortKey | "",
): ProjectSortKey | "" {
  const preferred = resourceState(state, projectRootKey(projectKey, wireSortKey));
  if (preferred && isGraphResource(preferred)) return wireSortKey;
  // The preferred root has not answered yet. The other order's root, when it
  // has, keeps the project's rows on screen in the reader's chosen order until
  // the preferred read arrives.
  const other = wireSortKey === "" ? "lastActivity" : "";
  const fallback = resourceState(state, projectRootKey(projectKey, other));
  return fallback && isGraphResource(fallback) ? other : "";
}
/** The offset a project tier continues from under `wireSortKey`, or `fallback`
 * while that order's root holds no rows to continue. */
export function projectContinuationOffset(
  state: ReturnType<typeof navigationStore.getState>,
  projectKey: string,
  tier: TreeTier,
  wireSortKey: ProjectSortKey | "",
  fallback: number,
): number {
  const ordered = railResources(state, { order: wireSortKey || "createdAt", wireSortKey });
  const project = allRailProjects(ordered).find((candidate) => candidate.key === projectKey);
  const offset = project?.nextOffsets?.[tier];
  return typeof offset === "number" ? offset : fallback;
}
function projectsFor(
  state: ReturnType<typeof navigationStore.getState>,
  catalog: CatalogKind,
  pages: ProjectPages,
  order: ProjectSessionOrderPref,
  wireSortKey: ProjectSortKey | "",
): RailProject[] {
  const output: RailProject[] = [];
  const seen = new Set<string>();
  const catalogResources = [...state.resources.values()]
    .filter(
      (resource): resource is GraphResource =>
        resource.key.kind === "catalog" &&
        resource.key.catalog === catalog &&
        resource.data !== null &&
        isGraphResource(resource) &&
        resource.normalized.presence !== "gone",
    )
    .sort((a, b) =>
      a.key.kind === "catalog" && b.key.kind === "catalog"
        ? a.key.offset - b.key.offset || a.key.limit - b.key.limit
        : 0,
    );
  for (const resource of catalogResources) {
    const root = resource.normalized.graph.containers.get(navigationRootContainerKey(resource.key, "projects"));
    const summaries = (root?.children ?? []).flatMap((entityKey) => {
      const entity = resource.normalized.graph.entities.get(entityKey);
      if (entity?.kind !== "project" || !entity.value || typeof entity.value !== "object") return [];
      return [entity.value as NavigationProjectSummary];
    });
    for (const summary of summaries) {
      const key = projectDisplayKey(summary.key, catalog);
      if (seen.has(key)) continue;
      seen.add(key);
      // A recent-activity order reads its own root resource. Until that read
      // answers, the default order's root (already on screen) still supplies
      // the rows, so switching the preference never blanks a project.
      const rootState = state.resources.get(projectRootKeyID(key, projectRootOrder(state, key, wireSortKey)));
      const graphProject =
        rootState && isGraphResource(rootState) ? projectFromGraph(summary, key, rootState, pages, order) : null;
      if (graphProject) {
        output.push(graphProject);
        continue;
      }
      const rootLoaded = !!rootState && rootState.data !== null && rootState.normalized?.presence !== "gone";
      output.push(
        projectFromSummary(summary, key, rootLoaded, rootState?.error ? errorText(rootState.error) : undefined),
      );
    }
  }
  return output;
}
function catalogOverflowFor(
  state: ReturnType<typeof navigationStore.getState>,
  catalog: CatalogKind,
): { remaining: number; offset: number; limit: number } | undefined {
  const pages = [...state.resources.values()]
    .filter(
      (resource): resource is GraphResource =>
        resource.key.kind === "catalog" &&
        resource.key.catalog === catalog &&
        resource.data !== null &&
        isGraphResource(resource) &&
        resource.normalized.presence !== "gone",
    )
    .sort((a, b) =>
      a.key.kind === "catalog" && b.key.kind === "catalog"
        ? a.key.offset - b.key.offset || a.key.limit - b.key.limit
        : 0,
    );
  const last = pages.at(-1);
  if (!last) return undefined;
  const remaining = (last.data as { remaining?: number } | null)?.remaining ?? 0;
  if (remaining <= 0) return undefined;
  const pageKey = last.key.kind === "catalog" ? last.key : { offset: 0, limit: 100 };
  return {
    remaining,
    offset: nextNavigationOffset(pageKey.offset, returnedRootRows(last, "projects")),
    limit: pageKey.limit,
  };
}
export interface RailResourceOptions {
  order?: ProjectSessionOrderPref;
  wireSortKey?: ProjectSortKey | "";
}
export function railResources(
  state: ReturnType<typeof navigationStore.getState>,
  options: RailResourceOptions = {},
): RailResources {
  const order = options.order ?? "createdAt";
  const wireSortKey = options.wireSortKey ?? "";
  const live = loadedSection(state, "live");
  const needsYou = loadedSection(state, "needs_you");
  const pinCatalog = [...state.resources.values()]
    .filter((resource) => resource.key.kind === "pin_catalog" && resource.data !== null)
    .sort((a, b) => (a.key.kind === "pin_catalog" && b.key.kind === "pin_catalog" ? a.key.offset - b.key.offset : 0))
    .flatMap(
      (resource) =>
        (resource.data as { pin_sections: Array<{ id: string; name: string; count: number }> }).pin_sections,
    );
  const pinCounts = new Map<string, number>();
  for (const descriptor of pinCatalog)
    if (!pinCounts.has(descriptor.id)) pinCounts.set(descriptor.id, descriptor.count);
  const pinSections = selectPinSections(state)
    .map((section) => {
      const pages = [...state.resources.values()]
        .filter(
          (resource): resource is GraphResource =>
            resource.key.kind === "pin_section" &&
            resource.key.sectionId === section.id &&
            resource.data !== null &&
            isGraphResource(resource),
        )
        .sort((a, b) =>
          a.key.kind === "pin_section" && b.key.kind === "pin_section"
            ? a.key.offset - b.key.offset || a.key.limit - b.key.limit
            : 0,
        );
      const last = pages.at(-1);
      const pageKey = last?.key.kind === "pin_section" ? last.key : { offset: 0, limit: 50 };
      const remaining = (last?.data as { remaining?: number } | null)?.remaining ?? 0;
      // Until a section's pages load, the manifest's own rows paint it.
      const graphSessions = pages.length
        ? dedupeSessions(pages.flatMap((resource) => graphSessionsForResource(resource)))
        : null;
      return {
        id: section.id,
        name: section.name,
        member_count: pinCounts.get(section.id) ?? section.sessions.length,
        remaining,
        offset: nextNavigationOffset(pageKey.offset, last ? returnedRootRows(last, "sessions") : 0),
        limit: pageKey.limit,
        sessions:
          graphSessions ?? dedupeSessions(sessions(section.sessions, `pin:${section.id}`, undefined, section.id)),
      };
    })
    .filter((section) => section.sessions.length > 0);
  const pages = projectPagesByKey(state.resources);
  const projects = projectsFor(state, "projects", pages, order, wireSortKey);
  const archivedProjects = projectsFor(state, "archived_projects", pages, order, wireSortKey).map(asArchivedProject);
  // An older hub can list active and archived projects together in the
  // test_runs catalog. Placement follows each summary's is_archived; the
  // project keeps test_runs as its catalog so its pages and archived list are
  // still read from the catalog that served it.
  for (const project of projectsFor(state, "test_runs", pages, order, wireSortKey)) {
    (project.is_archived === true ? archivedProjects : projects).push({
      ...project,
      catalog: "test_runs",
    });
  }
  return {
    live: live.sessions,
    needsYou: needsYou.sessions,
    liveOverflow: { remaining: live.remaining, offset: live.offset, limit: live.limit },
    needsYouOverflow: { remaining: needsYou.remaining, offset: needsYou.offset, limit: needsYou.limit },
    pinSections,
    projects,
    archivedProjects,
    catalogOverflow: {
      projects: catalogOverflowFor(state, "projects"),
      archived_projects: catalogOverflowFor(state, "archived_projects"),
      test_runs: catalogOverflowFor(state, "test_runs"),
    },
  };
}
export const adaptNavigationResources = (
  state: ReturnType<typeof navigationStore.getState>,
  lists: Readonly<Record<string, ArchivedList>> = {},
): RailResources => withArchivedLists(railResources(state), lists);
export function nonEmpty(resources: RailResources): boolean {
  return (
    resources.live.length > 0 ||
    resources.needsYou.length > 0 ||
    resources.pinSections.length > 0 ||
    resources.projects.length > 0 ||
    resources.archivedProjects.length > 0
  );
}

import type {
  ArchivedList,
  NavigationProjectResource,
  NavigationSessionLocation,
  NavigationSessionSummary,
} from "@evener/appwire-client";
import {
  canonicalResourceKey,
  isNavigationUnavailable,
  type NavigationStoreState,
  type NormalizedResource,
  navigationOwnedContainerKey,
  navigationViewScope,
  type ResourceKey,
  selectGlobalRows,
  selectPinSections,
} from "@evener/appwire-client/state/navigation";
import type { IsExpanded, RailSession, SessionRailNode } from "../../shell/rail/railNodes";

export {
  findSessionNode,
  type NavigationPinSectionSummary,
  type NavigationStoreState,
  relativeAge,
  selectAttentionSummary,
  selectDisplaySources,
  selectExpanded,
  selectGlobalRows,
  selectLiveRows,
  selectLocation,
  selectNeedsYouCount,
  selectNeedsYouRows,
  selectNextSectionOffset,
  selectPinSectionSummaries,
  selectPinSections,
  selectProjectPage,
  selectProjectResource,
  selectProjectSummaries,
  selectSectionCanDemand,
  selectSectionRemaining,
  selectSessionSummary,
  selectSources,
} from "@evener/appwire-client/state/navigation";

type SessionArchiveEntry = { ref: string; archived: boolean };

function locationArchiveValue(location: NavigationSessionLocation): boolean | undefined {
  if (location.session !== undefined) {
    // A nested session carries its root's tier; its own flag is the archive decision.
    return location.top_level && location.tier === "archived" ? true : location.session.archived === true;
  }
  if (location.top_level && location.tier !== undefined) return location.tier === "archived";
  return undefined;
}

function* rowArchiveEntries(rows: readonly NavigationSessionSummary[] | undefined): Generator<SessionArchiveEntry> {
  for (const row of rows ?? []) {
    yield { ref: row.ref, archived: row.archived === true };
    yield* rowArchiveEntries(row.children);
  }
}

function canonicalLocationRef(ref: string): string {
  const key = canonicalResourceKey({ kind: "location", ref });
  return key.kind === "location" ? key.ref : ref;
}

function* locationArchiveEntries(state: NavigationStoreState): Generator<SessionArchiveEntry> {
  for (const resource of state.resources.values()) {
    if (resource.key.kind !== "location" || isNavigationUnavailable(resource.error)) continue;
    const location = resource.data as NavigationSessionLocation | null;
    if (!location) continue;
    const archived = locationArchiveValue(location);
    if (archived !== undefined) yield { ref: canonicalLocationRef(resource.key.ref), archived };
  }
}

function* summaryArchiveEntries(state: NavigationStoreState): Generator<SessionArchiveEntry> {
  yield* rowArchiveEntries([
    ...selectGlobalRows(state),
    ...selectPinSections(state).flatMap((section) => section.sessions),
  ]);
  // Match selectSessionSummary's resource pass order so both paths resolve duplicates identically.
  for (const resource of state.resources.values()) {
    if (resource.key.kind === "project_page") {
      const data = resource.data as { sessions?: NavigationSessionSummary[] } | null;
      yield* rowArchiveEntries(data?.sessions);
    }
    if (resource.key.kind === "project") {
      const data = resource.data as {
        current?: { sessions?: NavigationSessionSummary[] };
        recent?: { sessions?: NavigationSessionSummary[] };
      } | null;
      for (const tier of [data?.current, data?.recent]) yield* rowArchiveEntries(tier?.sessions);
    }
    if (resource.key.kind === "location" && !isNavigationUnavailable(resource.error)) {
      const data = resource.data as { session?: NavigationSessionSummary } | null;
      if (data?.session) yield* rowArchiveEntries([data.session]);
    }
  }
}

function* archivedListArchiveEntries(
  archivedLists: Readonly<Record<string, ArchivedList>>,
): Generator<SessionArchiveEntry> {
  const stack = Object.values(archivedLists).flatMap((list) => [...list.rows]);
  for (let row = stack.pop(); row !== undefined; row = stack.pop()) {
    yield { ref: row.ref, archived: row.archived === true };
    stack.push(...row.children);
  }
}

/** Effective archived state from navigation, falling back to the archived list while it lands. */
export function selectSessionArchived(
  ref: string,
  state: NavigationStoreState,
  archivedLists?: Readonly<Record<string, ArchivedList>>,
): boolean | undefined {
  const canonicalRef = canonicalLocationRef(ref);
  for (const entry of locationArchiveEntries(state)) {
    if (entry.ref === canonicalRef) return entry.archived;
  }
  for (const entry of summaryArchiveEntries(state)) {
    if (entry.ref === ref) return entry.archived;
  }
  if (archivedLists !== undefined) {
    for (const entry of archivedListArchiveEntries(archivedLists)) if (entry.ref === ref) return entry.archived;
  }
  return undefined;
}

export function selectProjectSessionRefs(projectKey: string, state: NavigationStoreState): string[] {
  const refs = new Set<string>();
  const add = (...groups: readonly (readonly NavigationSessionSummary[])[]): void => {
    for (const rows of groups) {
      for (const row of rows) {
        refs.add(row.ref);
        add(row.children);
      }
    }
  };
  for (const { key, data, error } of state.resources.values()) {
    if (key.kind === "project" && key.projectKey === projectKey) {
      const project = data as NavigationProjectResource | null;
      add(project?.current.sessions ?? [], project?.recent.sessions ?? []);
    } else if (key.kind === "project_page" && key.projectKey === projectKey && key.tier !== "archived") {
      add((data as { sessions?: NavigationSessionSummary[] } | null)?.sessions ?? []);
    } else if (key.kind === "location" && !isNavigationUnavailable(error)) {
      const location = data as NavigationSessionLocation | null;
      if (location?.project_key !== projectKey) continue;
      refs.add(location.ref);
      add(location.session?.children ?? []);
    }
  }
  return [...refs];
}

type NormalizedSessionCacheEntry = Readonly<{
  childContainer: object | undefined;
  children: readonly RailSession[];
  contextKey: string;
  value: RailSession;
}>;
type NormalizedNodeCacheEntry = Readonly<{
  childContainer: object | undefined;
  session: RailSession;
  children: readonly SessionRailNode[];
  expanded: boolean;
  value: SessionRailNode;
}>;

const normalizedSessionCache = new WeakMap<object, NormalizedSessionCacheEntry>();
const normalizedNodeCache = new WeakMap<object, WeakMap<IsExpanded, NormalizedNodeCacheEntry>>();
const normalizedRailModelCache = new WeakMap<object, WeakMap<IsExpanded, Map<string, NormalizedRailModel>>>();
const collapsedNodeLookup: IsExpanded = (_id, defaultExpanded) => defaultExpanded;
export interface NormalizedRailModel {
  readonly sessions: ReadonlyMap<string, RailSession>;
  readonly nodes: ReadonlyMap<string, SessionRailNode>;
}
export function selectRailModel(
  resource: NormalizedResource,
  isExpanded: IsExpanded = collapsedNodeLookup,
): NormalizedRailModel {
  const resourceContext = normalizedSessionContext(resource.key);
  const contextKey = `${navigationViewScope(resource.key)}\0${normalizedSessionContextKey(resourceContext)}`;
  const cachedModel = normalizedRailModelCache
    .get(resource.graph as object)
    ?.get(isExpanded)
    ?.get(contextKey);
  if (cachedModel) return cachedModel;
  const sessions = new Map<string, RailSession>();
  const nodes = new Map<string, SessionRailNode>();
  const entityContexts = new Map<string, NormalizedSessionContext>();
  if (resource.key.kind === "project") {
    const projectKey = resource.key.projectKey;
    const projectEntity = [...resource.graph.entities.values()].find(
      (entity) =>
        entity.kind === "project" &&
        entity.value !== null &&
        typeof entity.value === "object" &&
        (entity.value as Record<string, unknown>).key === projectKey,
    );
    const visit = (entityKey: string, context: NormalizedSessionContext): void => {
      entityContexts.set(entityKey, context);
      const children =
        resource.graph.containers.get(navigationOwnedContainerKey(entityKey, "children"))?.children ?? [];
      for (const child of children) visit(child, context);
    };
    if (projectEntity) {
      for (const tier of ["current", "recent", "archived"] as const) {
        const children =
          resource.graph.containers.get(navigationOwnedContainerKey(projectEntity.key, tier))?.children ?? [];
        const context = { ...resourceContext, tier };
        for (const child of children) visit(child, context);
      }
    }
  }
  const sameIdentities = (left: readonly unknown[], right: readonly unknown[]) =>
    left.length === right.length && left.every((item, index) => item === right[index]);
  const buildSession = (
    entityKey: string,
    stack = new Set<string>(),
    context = entityContexts.get(entityKey) ?? resourceContext,
  ): RailSession | undefined => {
    if (stack.has(entityKey)) return undefined;
    const alreadyBuilt = sessions.get(entityKey);
    if (alreadyBuilt) return alreadyBuilt;
    const entity = resource.graph.entities.get(entityKey);
    if (entity?.kind !== "session" || !entity.value || typeof entity.value !== "object") return undefined;
    const value = entity.value as Record<string, unknown>;
    const nextStack = new Set(stack).add(entityKey);
    const childContainer = resource.graph.containers.get(navigationOwnedContainerKey(entityKey, "children"));
    const children = (childContainer?.children ?? []).flatMap((child) => {
      const item = buildSession(child, nextStack, entityContexts.get(child) ?? context);
      return item ? [item] : [];
    });
    const cached = normalizedSessionCache.get(entity as object);
    if (
      cached &&
      cached.childContainer === childContainer &&
      cached.contextKey === normalizedSessionContextKey(context) &&
      sameIdentities(cached.children, children)
    ) {
      sessions.set(entityKey, cached.value);
      return cached.value;
    }
    const frozenChildren = Object.freeze(children);
    const session = Object.freeze({
      ...(value as unknown as RailSession),
      ...context,
      row_id: entity.key,
      children: frozenChildren,
    }) as unknown as RailSession;
    normalizedSessionCache.set(
      entity as object,
      Object.freeze({
        childContainer,
        children: frozenChildren,
        contextKey: normalizedSessionContextKey(context),
        value: session,
      }),
    );
    sessions.set(entityKey, session);
    return session;
  };
  for (const entity of resource.graph.entities.values()) buildSession(entity.key);
  const buildNode = (entityKey: string, stack = new Set<string>()): SessionRailNode | undefined => {
    if (stack.has(entityKey)) return undefined;
    const alreadyBuilt = nodes.get(entityKey);
    if (alreadyBuilt) return alreadyBuilt;
    const entity = resource.graph.entities.get(entityKey);
    if (entity?.kind !== "session") return undefined;
    const session = buildSession(entityKey, stack, entityContexts.get(entityKey) ?? resourceContext);
    if (!session) return undefined;
    const nextStack = new Set(stack).add(entityKey);
    const childContainer = resource.graph.containers.get(navigationOwnedContainerKey(entityKey, "children"));
    const children = (childContainer?.children ?? []).flatMap((child) => {
      const childNode = buildNode(child, nextStack);
      return childNode ? [childNode] : [];
    });
    const cacheEntries = normalizedNodeCache.get(entity as object);
    const cached = cacheEntries?.get(isExpanded);
    const expanded = isExpanded(entity.key, false);
    let node: SessionRailNode;
    if (
      cached &&
      cached.session === session &&
      cached.childContainer === childContainer &&
      cached.expanded === expanded &&
      sameIdentities(cached.children, children)
    ) {
      node = cached.value;
    } else {
      const frozenChildren = Object.freeze(children);
      node = Object.freeze({
        id: entity.key,
        kind: "session" as const,
        session,
        expanded,
        children: frozenChildren,
      }) as unknown as SessionRailNode;
      const entries = cacheEntries ?? new WeakMap<IsExpanded, NormalizedNodeCacheEntry>();
      entries.set(
        isExpanded,
        Object.freeze({ childContainer, session, children: frozenChildren, expanded, value: node }),
      );
      if (!cacheEntries) normalizedNodeCache.set(entity as object, entries);
    }
    nodes.set(entityKey, node);
    return node;
  };
  for (const entity of resource.graph.entities.values()) buildNode(entity.key);
  const model = Object.freeze({ sessions, nodes });
  let models = normalizedRailModelCache.get(resource.graph as object);
  if (!models) {
    models = new WeakMap();
    normalizedRailModelCache.set(resource.graph as object, models);
  }
  let contextModels = models.get(isExpanded);
  if (!contextModels) {
    contextModels = new Map();
    models.set(isExpanded, contextModels);
  }
  contextModels.set(contextKey, model);
  return model;
}

type NormalizedSessionContext = Readonly<Pick<RailSession, "tier" | "project_key" | "pin_section_id">>;

function normalizedSessionContext(key: ResourceKey): NormalizedSessionContext {
  switch (key.kind) {
    case "section":
      return { tier: key.section };
    case "project":
      return { project_key: key.projectKey };
    case "project_page":
      return { project_key: key.projectKey, tier: key.tier };
    case "pin_section":
      return { pin_section_id: key.sectionId };
    default:
      return {};
  }
}

function normalizedSessionContextKey(context: NormalizedSessionContext): string {
  return `${context.tier ?? ""}\0${context.project_key ?? ""}\0${context.pin_section_id ?? ""}`;
}

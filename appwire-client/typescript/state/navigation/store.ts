// The navigation store core: one instance owns everything a hub connection's
// navigation state is made of - the capability and generation, the
// revalidator's loaded resources, the attention summary, the boot fan-out
// and the rail's expand state. The host supplies the client to read through
// and where expansion is persisted; the store owns its own boot scheduling
// and the one deadline navigation has, the convergence wait.
//
// Framework-free: no React, no zustand, no DOM, no storage API. Each app
// binds its view layer to the triple and its storage to the persistence port.
import type { AppwireClientLike } from "../../clientLike";
import { createFrameworkFreeStore, type FrameworkFreeStore } from "../../frameworkFreeStore";
import type {
  NavigationReadResponse as AppwireNavigationReadResponse,
  AttentionChanged,
  AttentionSummary,
  InitializeResponse,
  NavigationCapability,
  NavigationInvalidatedPayload,
  NavigationInvalidationTarget,
  NavigationManifest,
  NavigationMutation,
  NavigationPinSectionCatalog,
  NavigationProjectCatalog,
  NavigationProjectPage,
  NavigationProjectResource,
  NavigationReadBase,
  NavigationReadParams,
  NavigationSectionResource,
  NavigationSessionLocation,
} from "../../types.gen";
import {
  type DecodedNavigationResponse,
  decodeNavigationResponse,
  materializeNavigationResource,
  type NormalizedResource,
  normalizedGraphFromSnapshot,
  snapshotResource,
} from "./codec";
import { isSequenceGap } from "./invalidation";
import { applyDelta, reconcileSnapshot } from "./merge";
import {
  isGenerationMismatch,
  isRevalidatorDisposed,
  type NavigationInvalidationWaiter,
  NavigationRevalidator,
} from "./revalidator";
import { selectListedPinSectionIDs, selectProjectSummaries, selectSectionCanDemand } from "./selectors";
import {
  canonicalResourceKey,
  isNavigationUnavailable,
  isSettledGone,
  keyID,
  NAVIGATION_CATALOG_LIMIT,
  NAVIGATION_SECTION_LIMIT,
  NavigationBaseInvalidError,
  type NavigationRequest,
  nextNavigationOffset,
  type ProjectSortKey,
  projectAddress,
  type ResourceKey,
  type ResourceState,
} from "./types";

/** The client surface the navigation store calls. Measured against the core:
 * a read per resource, the invalidation and attention notifications, the
 * ready edge a reconnect arrives on, and the connect a cold start awaits. */
export type NavigationClient = Pick<AppwireClientLike, "connect" | "request" | "onNotification" | "onReady">;

/** Reads and writes the rail's per-row expand state. The store never names a
 * storage API itself: a browser binds this to localStorage, and a host with
 * nowhere to keep expansion binds one that keeps it in memory. */
export interface NavigationPersistence {
  /** The map the host has kept, or an empty one when it has none. */
  readExpansion(): Map<string, boolean>;
  /** Keeps the map. Best-effort: a host that cannot store it drops it. */
  writeExpansion(expansion: ReadonlyMap<string, boolean>): void;
}

/** The expansion id of a project's row. Namespaced, so the same project can
 * carry independent expand state wherever else it is rendered. */
export function projectNodeExpansionKey(projectKey: string): string {
  return `projectnode:${projectKey}`;
}

type ResourceMap = ReadonlyMap<string, ResourceState>;

/** Bound for waiting on a post-mutation invalidation before falling back to a
 * targeted refresh. Invalidations are local hub notifications and normally
 * arrive in milliseconds; the bound only fires when the hub legitimately
 * emits nothing (e.g. shutting down an already-exited session is a success
 * no-op), so the action still converges instead of hanging forever. */
export const NAVIGATION_INVALIDATION_TIMEOUT_MS = 10_000;

/** True when error is this store's not-initialized rejection (a waiter armed
 * while no revalidator existed — e.g. a shutdown action racing client
 * replacement, with navigation becoming v3 before convergence begins). There
 * is nothing to converge against yet the caller's mutation already committed,
 * so callers treat it as a successful no-op. */
function isNavigationNotInitialized(error: unknown): boolean {
  return error instanceof Error && error.message.includes("navigation is not initialized");
}

export interface NavigationStoreState {
  capability: NavigationCapability | null;
  clientGenerationID: string;
  lastSequence: number;
  manifest: ResourceState<NavigationManifest> | null;
  resources: ResourceMap;
  visibleResourceKeys: ReadonlySet<string>;
  expanded: ReadonlyMap<string, boolean>;
  attention: { changed: AttentionChanged[]; summary: AttentionSummary | null };
  mode: "unknown" | "v3" | "error";
  protocolError: Error | null;
  loadManifest(): Promise<ResourceState<NavigationManifest>>;
  loadSection(
    section: "live" | "needs_you",
    offset?: number,
    limit?: number,
  ): Promise<ResourceState<NavigationSectionResource>>;
  loadCatalog(
    catalog: "projects" | "archived_projects" | "test_runs",
    offset?: number,
    limit?: number,
  ): Promise<ResourceState<NavigationProjectCatalog>>;
  loadPinCatalog(offset?: number, limit?: number): Promise<ResourceState<NavigationPinSectionCatalog>>;
  loadPinCatalogPages(force?: boolean): Promise<void>;
  loadPinSection(sectionId: string, offset?: number, limit?: number): Promise<ResourceState<NavigationSectionResource>>;
  trackPinSection(sectionId: string): void;
  loadProject(projectKey: string, sortKey?: ProjectSortKey): Promise<ResourceState<NavigationProjectResource>>;
  loadProjectPage(
    projectKey: string,
    tier: "current" | "recent" | "archived",
    offset?: number,
    limit?: number,
    sortKey?: ProjectSortKey,
  ): Promise<ResourceState<NavigationProjectPage>>;
  /** A one-shot call owns its result until settlement. A retained read ends with its caller's placement lease. */
  lookupLocation(ref: string, scope?: "retained"): Promise<ResourceState<NavigationSessionLocation>>;
  retainLocation(ref: string): () => void;
  /** Records one rail row's expand state under any rail node id (a project's
   * row, a section fold, a host fold or a host copy) in the store's one
   * expansion map, then hands the whole map to the persistence port. Unlike
   * setExpanded this reads no project: the caller owns whatever hydration the
   * row it toggled needs. */
  setRowExpanded(id: string, expanded: boolean): void;
  setExpanded(projectKey: string, expanded: boolean): void;
  toggleExpanded(projectKey: string): void;
  awaitNavigationTargets(targets: NavigationInvalidationTarget[], generationID?: string): Promise<void>;
  awaitNavigationInvalidation(
    predicate?: (payload: NavigationInvalidatedPayload) => boolean,
  ): NavigationInvalidationWaiter;
  applyNavigationMutation(mutation: NavigationMutation, options?: { signal?: AbortSignal }): Promise<void>;
}

const initialAttention = { changed: [], summary: null };
const PAGE_LIMIT = NAVIGATION_SECTION_LIMIT;
const CATALOG_LIMIT = NAVIGATION_CATALOG_LIMIT;
const NAVIGATION_CATALOGS = ["projects", "archived_projects", "test_runs"] as const;
const key = (resourceKey: ResourceKey) => Object.freeze(canonicalResourceKey(resourceKey));
function pinCatalogData(page: ResourceState<NavigationPinSectionCatalog>): NavigationPinSectionCatalog {
  if (page.error) throw page.error;
  if (!page.data || page.stale) throw new Error("pin catalog did not load");
  return page.data;
}
function provisionalForGeneration<T>(state: ResourceState<T>, generationID: string): ResourceState<T> {
  if (state.generationID === generationID) return state;
  return Object.freeze({
    ...state,
    generationID,
    loadedRevision: null,
    targetRevision: null,
    etag: null,
    version: undefined,
    stale: true,
    loading: false,
    error: null,
  });
}
class NavigationProtocolError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(`navigation protocol: ${message}`, options);
  }
}
type RecordValue = Record<string, unknown>;
const record = (value: unknown): value is RecordValue => !!value && typeof value === "object" && !Array.isArray(value);
const string = (value: unknown): value is string => typeof value === "string";
const bool = (value: unknown): value is boolean => typeof value === "boolean";
const count = (value: unknown): value is number => Number.isSafeInteger(value) && (value as number) >= 0;
function isNavigationManifest(value: unknown): value is NavigationManifest {
  if (!value || typeof value !== "object") return false;
  const manifest = value as Partial<NavigationManifest>;
  const descriptor = (candidate: unknown) =>
    !!candidate && typeof candidate === "object" && count((candidate as { count?: unknown }).count);
  return (
    string(manifest.generation_id) &&
    count(manifest.revision) &&
    Array.isArray(manifest.sources) &&
    manifest.sources.every(
      (source) =>
        record(source) && string(source.id) && string(source.label) && string(source.kind) && bool(source.online),
    ) &&
    record(manifest.attentionSummary) &&
    count(manifest.attentionSummary.needsYou) &&
    count(manifest.attentionSummary.error) &&
    count(manifest.attentionSummary.working) &&
    !!manifest.sections &&
    descriptor(manifest.sections.live) &&
    descriptor(manifest.sections.needs_you) &&
    descriptor(manifest.sections.pin_sections) &&
    !!manifest.catalogs &&
    descriptor(manifest.catalogs.projects) &&
    descriptor(manifest.catalogs.archived_projects) &&
    descriptor(manifest.catalogs.test_runs)
  );
}
function isNavigationProjectResource(value: unknown): value is NavigationProjectResource {
  if (!value || typeof value !== "object") return false;
  const project = value as Partial<NavigationProjectResource>;
  return [project.current, project.recent, project.archived].every(
    (tier) => !!tier && Array.isArray(tier.sessions) && Number.isSafeInteger(tier.remaining),
  );
}
function assertNavigationPageProgress(k: ResourceKey, value: unknown): void {
  if (!record(value)) return;
  let rows = 0;
  let remaining = 0;
  switch (k.kind) {
    case "section":
    case "pin_section":
    case "project_page":
      rows = Array.isArray(value.sessions) ? value.sessions.length : 0;
      remaining = count(value.remaining) ? value.remaining : 0;
      break;
    case "pin_catalog":
      rows = Array.isArray(value.pin_sections) ? value.pin_sections.length : 0;
      remaining = count(value.remaining) ? value.remaining : 0;
      break;
    case "catalog":
      rows = Array.isArray(value.projects) ? value.projects.length : 0;
      remaining = count(value.remaining) ? value.remaining : 0;
      break;
    case "project":
      for (const candidate of [value.current, value.recent, value.archived]) {
        if (!record(candidate)) continue;
        rows += Array.isArray(candidate.sessions) ? candidate.sessions.length : 0;
        remaining += count(candidate.remaining) ? candidate.remaining : 0;
      }
      break;
    default:
      return;
  }
  if (rows === 0 && remaining > 0) {
    throw new NavigationProtocolError(`${k.kind} returned no rows with remaining data`);
  }
}
function paramsFor(k: ResourceKey, base: NavigationReadBase | undefined): NavigationReadParams {
  const conditional = { representationVersion: 3 as const, ...(base ? { base } : {}) };
  switch (k.kind) {
    case "manifest":
      return { resource: "manifest", ...conditional };
    case "section":
      return { resource: "section", section: k.section, offset: k.offset, limit: k.limit, ...conditional };
    case "pin_catalog":
      return { resource: "pin_catalog", offset: k.offset, limit: k.limit, ...conditional };
    case "pin_section":
      return { resource: "pin_section", sectionId: k.sectionId, offset: k.offset, limit: k.limit, ...conditional };
    case "catalog":
      return { resource: "catalog", catalog: k.catalog, offset: k.offset, limit: k.limit, ...conditional };
    case "project":
      return {
        resource: "project",
        projectKey: k.projectKey,
        ...(k.catalog ? { catalog: k.catalog } : {}),
        ...(k.sortKey ? { sortKey: k.sortKey } : {}),
        ...conditional,
      };
    case "project_page":
      return {
        resource: "project_page",
        projectKey: k.projectKey,
        ...(k.catalog ? { catalog: k.catalog } : {}),
        tier: k.tier,
        offset: k.offset,
        limit: k.limit,
        ...(k.sortKey ? { sortKey: k.sortKey } : {}),
        ...conditional,
      };
    case "location":
      return { resource: "location", ref: k.ref, ...conditional };
  }
}
function nonemptyCatalogs(manifest: NavigationManifest): Array<(typeof NAVIGATION_CATALOGS)[number]> {
  return NAVIGATION_CATALOGS.filter((catalog) => manifest.catalogs[catalog].count > 0);
}

// Single capability gate for boot and reconnect: envelope version 1 with an
// advertised v3 representation. Returns the protocol error for the store to
// publish, or null when the capability is acceptable.
function navigationCapabilityError(cap: NavigationCapability): Error | null {
  if (cap.version !== 1) return new Error(`unsupported navigation capability version ${cap.version}`);
  if (!cap.readVersions?.includes(3)) return new Error("navigation server does not advertise representation v3");
  return null;
}

/** One hub connection's navigation state, plus the three things only the
 * instance can do: wire a client, wait for a mutation to converge, and go
 * back to its initial state. */
export interface NavigationStore extends FrameworkFreeStore<NavigationStoreState> {
  /** Wires a client and starts boot; returns that wiring's teardown. Called
   * again with the same client and no `initialize`, it is a no-op. */
  init(client: NavigationClient, initialize?: InitializeResponse | NavigationCapability | null): () => void;
  acquireBackgroundLivePages(): BackgroundLivePages;
  /** Await a matching invalidation, but fall back to converging `targets`
   * directly when none arrives within the timeout. A receipt only ends the
   * wait once `settled` confirms the caller's own change is reflected: the
   * hub commits shutdowns on its own refresh cycle, so an unrelated
   * invalidation can arrive first, and converging on it would return before
   * the session disappears. When `settled` is absent the first receipt wins,
   * so a caller with nothing observable to check takes the first receipt.
   * Resolves once the affected resources are settled either way. When
   * navigation is not initialized or in error, convergence is impossible and
   * the caller's mutation already committed, so this resolves immediately as
   * a successful no-op instead of surfacing a false failure. A generation
   * change also resolves: the reboot refetches everything. */
  awaitConvergence(
    invalidation: NavigationInvalidationWaiter,
    targets: NavigationInvalidationTarget[],
    opts?: {
      timeoutMs?: number;
      settled?: () => boolean;
      /** Re-arm the waiter after an unrelated receipt (same predicate the
       * caller used for the initial waiter). Omit to keep first-receipt wins. */
      rearm?: () => NavigationInvalidationWaiter;
    },
  ): Promise<void>;
  /** Drops the client, disposes the revalidator and returns the state to its
   * initial values, re-reading the host's persisted expansion. */
  reset(): void;
}

export interface BackgroundLivePages {
  load(offset: number, limit?: number): Promise<ResourceState<NavigationSectionResource>>;
  /** Re-reads one hidden page from the wire even when a fresh copy is already
   * cached. A paced retry uses this to confirm current authority over an
   * accepted-but-incomplete page; it registers the same background demand as
   * load and never registers foreground or visible demand. */
  refresh(offset: number, limit?: number): Promise<ResourceState<NavigationSectionResource>>;
  release(): void;
}

export interface NavigationStoreDeps {
  /** Where this host keeps rail expansion between visits. */
  persistence: NavigationPersistence;
}

export function createNavigationStore({ persistence }: NavigationStoreDeps): NavigationStore {
  /** The store's whole state: what the host persisted, plus the actions. */
  const navigationState = (): NavigationStoreState => ({
    capability: null,
    mode: "unknown",
    clientGenerationID: "",
    lastSequence: 0,
    manifest: null,
    resources: new Map(),
    visibleResourceKeys: new Set(),
    expanded: persistence.readExpansion(),
    attention: initialAttention,
    protocolError: null,
    ...actions(),
  });
  const store = createFrameworkFreeStore<NavigationStoreState>(() => navigationState());

  let activeClient: NavigationClient | null = null;
  let revalidator: NavigationRevalidator | null = null;
  let unsubs: Array<() => void> = [];
  // NOT the shared readyGenerationFence's generation (#1589, measured): this is
  // a client-WIRING epoch, bumped by init() and reset() only, so it spans every
  // reconnect of the wired client (init is a no-op then; see NavigationStore's
  // init contract above), and the revalidator's resetGeneration owns a
  // reconnect's hub-generation change. The fence's generation is
  // readiness-scoped instead (readyGenerationFence.ts), so adopting it would
  // fence out in-flight work a same-generation reconnect deliberately keeps
  // (store.test.ts), and its pair-mate `ownedClient !== activeClient` has no
  // fence analogue (teardown clears it without bumping).
  let bootEpoch = 0;
  let bootStartedEpoch = -1;
  let manifestFanout: { key: string; promise: Promise<void> } | null = null;
  const demands = new Map<string, { key: ResourceKey; foreground: boolean; background: Set<symbol> }>();
  const backgroundLeases = new Map<symbol, Set<string>>();
  const locationOwners = new Map<string, Set<symbol>>();
  const locationReads = new Map<string, Set<symbol>>();
  function retainLocation(ref: string, leases = locationOwners): () => void {
    const resourceKey = key({ kind: "location", ref });
    const id = keyID(resourceKey);
    const owners = leases.get(id) ?? new Set<symbol>();
    const owner = Symbol();
    owners.add(owner);
    leases.set(id, owners);
    return () => {
      if (leases.get(id) !== owners || !owners.delete(owner) || owners.size !== 0) return;
      leases.delete(id);
      if (locationOwners.has(id) || locationReads.has(id)) return;
      retire(resourceKey);
    };
  }
  /** Ends a resource's demand: its read stops, no reconnect or invalidation
   * asks for it again, and what it held leaves the state. */
  function retire(resourceKey: ResourceKey): void {
    const id = keyID(resourceKey);
    demands.delete(id);
    revalidator?.release(resourceKey);
    const { resources, visibleResourceKeys } = store.getState();
    if (!resources.has(id) && !visibleResourceKeys.has(id)) return;
    const remaining = new Map(resources);
    remaining.delete(id);
    const visible = new Set(visibleResourceKeys);
    visible.delete(id);
    store.setState({ resources: remaining, visibleResourceKeys: visible });
  }
  /** The pin catalog decides which pin sections exist, whatever a section's own
   * read answers: the hub refuses a section it does not know, and a refusal
   * alone keeps the rows on screen. */
  function retireUnlistedPinSections(state: ResourceState): void {
    if (state.key.kind !== "pin_catalog" || state.stale) return;
    const listed = selectListedPinSectionIDs(store.getState());
    if (!listed) return;
    for (const resourceKey of revalidator?.loadedKeys() ?? [])
      if (resourceKey.kind === "pin_section" && !listed.has(resourceKey.sectionId)) retire(resourceKey);
  }
  function retainConvergenceLocations(visibleKeys: ReadonlySet<string>, signal?: AbortSignal): () => void {
    const releases: Array<() => void> = [];
    for (const id of visibleKeys) {
      const resourceKey = demands.get(id)?.key;
      if (resourceKey?.kind === "location") releases.push(retainLocation(resourceKey.ref));
    }
    const release = () => {
      for (const releaseOne of releases.splice(0)) releaseOne();
    };
    if (signal) {
      if (signal.aborted) release();
      else signal.addEventListener("abort", release, { once: true });
    }
    return () => {
      signal?.removeEventListener("abort", release);
      release();
    };
  }
  function clearDemands(): void {
    locationReads.clear();
    demands.clear();
    backgroundLeases.clear();
  }
  function registerForeground(resourceKey: ResourceKey): void {
    const id = keyID(resourceKey);
    const demand = demands.get(id) ?? { key: resourceKey, foreground: false, background: new Set<symbol>() };
    demand.foreground = true;
    demands.set(id, demand);
    if (!store.getState().visibleResourceKeys.has(id)) {
      const visibleResourceKeys = new Set(store.getState().visibleResourceKeys);
      visibleResourceKeys.add(id);
      store.setState({ visibleResourceKeys });
    }
  }
  function registerBackground(resourceKey: ResourceKey, token: symbol): void {
    const id = keyID(resourceKey);
    const demand = demands.get(id) ?? { key: resourceKey, foreground: false, background: new Set<symbol>() };
    demand.background.add(token);
    demands.set(id, demand);
    backgroundLeases.get(token)?.add(id);
  }
  function releaseBackground(token: symbol): void {
    const ids = backgroundLeases.get(token);
    if (!ids) return;
    backgroundLeases.delete(token);
    for (const id of ids) {
      const demand = demands.get(id);
      if (!demand) continue;
      demand.background.delete(token);
      if (!demand.foreground && demand.background.size === 0) {
        demands.delete(id);
        revalidator?.release(demand.key);
        const resources = new Map(store.getState().resources);
        if (resources.delete(id)) store.setState({ resources });
      }
    }
  }
  function acquireBackgroundLivePages(): BackgroundLivePages {
    const token = Symbol("background-live-pages");
    backgroundLeases.set(token, new Set());
    let released = false;
    const retired = () => released || !backgroundLeases.has(token);
    const readPage = (offset: number, limit: number, force: boolean) => {
      if (retired()) return Promise.reject(new Error("background navigation lease released"));
      const resourceKey = key({ kind: "section", section: "live", offset, limit });
      registerBackground(resourceKey, token);
      if (force) {
        // force synchronously emits and may start the existing request before
        // it returns. A subscriber may release or reset this lease during that
        // publication, so re-check before the continuation reaches load, which
        // would otherwise re-register and start work for a retired lease.
        revalidator?.force([resourceKey]);
        if (retired()) return Promise.reject(new Error("background navigation lease released"));
      }
      return load<NavigationSectionResource>(resourceKey, token);
    };
    return {
      load: (offset, limit = PAGE_LIMIT) => readPage(offset, limit, false),
      refresh: (offset, limit = PAGE_LIMIT) => readPage(offset, limit, true),
      release: () => {
        if (released) return;
        released = true;
        releaseBackground(token);
      },
    };
  }
  function foregroundKeys(): ReadonlySet<string> {
    return new Set(store.getState().visibleResourceKeys);
  }
  function clearClientOwnedState(): void {
    clearDemands();
    store.setState({
      capability: null,
      clientGenerationID: "",
      lastSequence: 0,
      manifest: null,
      resources: new Map(),
      visibleResourceKeys: new Set(),
      attention: initialAttention,
      mode: "unknown",
      protocolError: null,
    });
  }
  function setResource(state: ResourceState): void {
    if (state.key.kind === "manifest") {
      store.setState({ manifest: state as ResourceState<NavigationManifest> });
      return;
    }
    const resources = new Map(store.getState().resources);
    resources.set(keyID(state.key), state);
    store.setState({ resources });
  }
  function publishResourceState(state: ResourceState): void {
    setResource(state);
    if (state.error instanceof NavigationProtocolError) {
      store.setState({ protocolError: state.error });
      if (state.key.kind !== "manifest") revalidator?.force([{ kind: "manifest" }]);
    }
  }
  function coordinateManifestState(state: ResourceState, epoch: number): void {
    if (
      state.key.kind !== "manifest" ||
      state.loading ||
      state.stale ||
      !state.data ||
      !isNavigationManifest(state.data)
    ) {
      return;
    }
    store.setState({ attention: { changed: [], summary: state.data.attentionSummary } });
    void fanOutManifestResources(state.data, epoch).catch(() => undefined);
  }
  function requestFor<T>(k: ResourceKey, client: NavigationClient): NavigationRequest<T> {
    return async (_signal, base) => {
      const response = await client.request("evener/navigation/read", paramsFor(k, base));
      if (!response || typeof response !== "object") throw new NavigationProtocolError("invalid response envelope");
      const { generationId, revision, etag: responseEtag } = response as AppwireNavigationReadResponse;
      let decoded: DecodedNavigationResponse;
      try {
        decoded = decodeNavigationResponse(k, base, response);
      } catch (cause) {
        if (cause instanceof NavigationBaseInvalidError) throw cause;
        throw new NavigationProtocolError("invalid v3 response", { cause });
      }
      const state = store.getState();
      const previous = (k.kind === "manifest" ? state.manifest : state.resources.get(keyID(k)))?.normalized ?? null;
      let normalized: NormalizedResource | undefined;
      if (decoded.status === "snapshot") {
        normalized = reconcileSnapshot(previous, snapshotResource(k, decoded));
      } else if (decoded.status === "delta") {
        if (!previous) throw new NavigationProtocolError("delta has no cached base");
        normalized = applyDelta(previous, decoded.delta, decoded.version);
      } else if (decoded.status === "gone") {
        normalized = Object.freeze({
          key: k,
          graph: normalizedGraphFromSnapshot({ metadata: {}, entities: [], containers: [] }),
          version: Object.freeze({ ...decoded.version }),
          presence: "gone",
        });
      } else {
        normalized = previous ?? undefined;
      }
      if (decoded.status !== "not_modified" && !normalized)
        throw new NavigationProtocolError("not_modified has no cached resource");
      const materialized =
        decoded.status === "not_modified" || decoded.status === "gone" || !normalized
          ? undefined
          : (materializeNavigationResource(normalized) as T);
      if (materialized !== undefined) assertNavigationPageProgress(k, materialized);
      return {
        status: decoded.status === "not_modified" ? 304 : 200,
        generationID: generationId,
        revision,
        etag: responseEtag,
        data: decoded.status === "gone" ? null : materialized,
        v3: decoded,
        normalized,
      };
    };
  }
  function load<T>(k: ResourceKey, backgroundToken?: symbol): Promise<ResourceState<T>> {
    if (!revalidator) return Promise.reject(new Error("navigation is not initialized"));
    const requestRevalidator = revalidator;
    const requestClient = activeClient;
    if (!requestClient) return Promise.reject(new Error("navigation is not initialized"));
    const resourceKey = key(k);
    if (backgroundToken) registerBackground(resourceKey, backgroundToken);
    else registerForeground(resourceKey);
    if (resourceKey.kind === "location" && !demands.has(keyID(resourceKey)))
      return Promise.reject(new Error("location demand released"));
    return requestRevalidator.load<T>(resourceKey, requestFor<T>(resourceKey, requestClient));
  }
  async function withProjectRecovery(
    displayKey: string,
    sortKey?: ProjectSortKey,
  ): Promise<ResourceState<NavigationProjectResource>> {
    const address = projectAddress(displayKey);
    const { projectKey, catalog } = address;
    const projectResourceKey = { kind: "project", ...address, ...(sortKey ? { sortKey } : {}) } as const;
    const first = await load<NavigationProjectResource>(projectResourceKey);
    // Only a settled tombstone triggers catalog recovery: a stale one retained
    // across a generation reset may precede the fresh response, and recovery
    // refetches catalogs rather than the project itself.
    const gone = isSettledGone(first);
    if (!gone && !isNavigationUnavailable(first.error)) return first;
    const state = store.getState();
    const catalogs = [...state.resources.values()].filter(
      (r) => r.key.kind === "catalog" && (!catalog || r.key.catalog === catalog),
    );
    const known = catalogs.filter((r) => {
      const data = r.data as NavigationProjectCatalog | null;
      return data?.projects.some((p) => p.key === projectKey) ?? false;
    });
    const candidates = known.length > 0 ? known : catalogs;
    if (candidates.length === 0) {
      const manifestKey = { kind: "manifest" } as const;
      revalidator?.force([manifestKey]);
      const manifest = await load<NavigationManifest>(manifestKey).catch(() => null);
      if (manifest?.data && !manifest.error && !manifest.stale && isNavigationManifest(manifest.data)) {
        await Promise.all(
          nonemptyCatalogs(manifest.data).map((catalog) =>
            store
              .getState()
              .loadCatalog(catalog)
              .catch(() => undefined),
          ),
        );
      }
    } else {
      revalidator?.force(candidates.map((r) => r.key));
      await Promise.all(candidates.map((r) => load(r.key).catch(() => undefined)));
    }
    const present = [...store.getState().resources.values()].some((r) => {
      if (r.key.kind !== "catalog" || (catalog && r.key.catalog !== catalog) || r.stale || r.error) return false;
      return (r.data as NavigationProjectCatalog | null)?.projects.some((p) => p.key === projectKey) ?? false;
    });
    if (!present) return first;
    if (gone) revalidator?.force([projectResourceKey]);
    return load<NavigationProjectResource>(projectResourceKey);
  }
  function applyMutation(mutation: NavigationMutation, visibleKeys: ReadonlySet<string>): Promise<void> {
    if (!revalidator) return Promise.reject(new Error("navigation is not initialized"));
    if (mutation.generation_id !== revalidator.generationID) {
      revalidator.resetGeneration(mutation.generation_id);
      store.setState({ clientGenerationID: mutation.generation_id, lastSequence: 0 });
    }
    for (const target of mutation.targets) revalidator.invalidate(target);
    revalidator.forceLocations();
    return revalidator.waitForTargets(mutation.targets, mutation.generation_id, visibleKeys);
  }
  /** The one ordered sequence behind every expansion action: publish, then
   * persist. Persistence is best-effort and must never cost the caller the
   * in-memory change, so the store publishes before it hands the map to the
   * host. */
  function commitRowExpansion(id: string, expanded: boolean): void {
    const next = new Map(store.getState().expanded);
    next.set(id, expanded);
    store.setState({ expanded: next });
    persistence.writeExpansion(next);
  }
  /** A project row's expansion also hydrates the project it just revealed. */
  function commitExpansion(projectKey: string, expanded: boolean): void {
    commitRowExpansion(projectKey, expanded);
    if (expanded && store.getState().mode === "v3") void hydrateProject(projectKey, bootEpoch);
  }
  function actions() {
    return {
      loadManifest: () => load<NavigationManifest>({ kind: "manifest" }),
      loadSection: (section: "live" | "needs_you", offset = 0, limit = PAGE_LIMIT) =>
        load<NavigationSectionResource>({ kind: "section", section, offset, limit }),
      loadCatalog: (catalog: "projects" | "archived_projects" | "test_runs", offset = 0, limit = CATALOG_LIMIT) =>
        load<NavigationProjectCatalog>({ kind: "catalog", catalog, offset, limit }),
      loadPinCatalog: (offset = 0, limit = CATALOG_LIMIT) =>
        load<NavigationPinSectionCatalog>({ kind: "pin_catalog", offset, limit }),
      loadPinCatalogPages: async (force = false) => {
        if (force && revalidator) {
          const loadedPages = [...store.getState().resources.values()]
            .filter((resource) => resource.key.kind === "pin_catalog")
            .map((resource) => resource.key);
          revalidator.force(loadedPages);
          const refreshedPages = await Promise.all(
            loadedPages.map((resourceKey) => load<NavigationPinSectionCatalog>(resourceKey)),
          );
          for (const page of refreshedPages) pinCatalogData(page);
        }
        let offset = 0;
        while (true) {
          const page = await load<NavigationPinSectionCatalog>({
            kind: "pin_catalog",
            offset,
            limit: CATALOG_LIMIT,
          });
          const data = pinCatalogData(page);
          if (data.remaining === 0) return;
          if (data.pin_sections.length === 0) throw new Error("pin catalog page did not advance");
          offset = nextNavigationOffset(offset, data.pin_sections.length);
        }
      },
      loadPinSection: (sectionId: string, offset = 0, limit = PAGE_LIMIT) =>
        load<NavigationSectionResource>({ kind: "pin_section", sectionId, offset, limit }),
      trackPinSection: (sectionId: string) => {
        if (!revalidator || !activeClient) return;
        const resourceKey = key({ kind: "pin_section", sectionId, offset: 0, limit: PAGE_LIMIT });
        registerForeground(resourceKey);
        revalidator.track(resourceKey, requestFor(resourceKey, activeClient));
      },
      loadProject: withProjectRecovery,
      loadProjectPage: (
        projectKey: string,
        tier: "current" | "recent" | "archived",
        offset = 0,
        limit = PAGE_LIMIT,
        sortKey?: ProjectSortKey,
      ) =>
        load<NavigationProjectPage>({
          kind: "project_page",
          ...projectAddress(projectKey),
          tier,
          offset,
          limit,
          ...(sortKey ? { sortKey } : {}),
        }),
      retainLocation,
      lookupLocation: (ref: string, scope?: "retained") => {
        const resourceKey = key({ kind: "location", ref });
        const release = scope === "retained" ? undefined : retainLocation(ref, locationReads);
        return load<NavigationSessionLocation>(resourceKey).finally(release);
      },
      awaitNavigationTargets: (targets: NavigationInvalidationTarget[], generationID?: string) => {
        if (!revalidator) return Promise.reject(new Error("navigation is not initialized"));
        return revalidator.waitForTargets(targets, generationID, foregroundKeys());
      },
      awaitNavigationInvalidation: (predicate?: (payload: NavigationInvalidatedPayload) => boolean) => {
        if (!revalidator)
          return {
            promise: Promise.reject(new Error("navigation is not initialized")),
            cancel: () => {},
          };
        return revalidator.waitForInvalidation(predicate);
      },
      applyNavigationMutation: (mutation: NavigationMutation, options?: { signal?: AbortSignal }) => {
        const visibleKeys = foregroundKeys();
        const release = retainConvergenceLocations(visibleKeys, options?.signal);
        return applyMutation(mutation, visibleKeys).finally(release);
      },
      setRowExpanded: (id: string, expanded: boolean) => commitRowExpansion(id, expanded),
      setExpanded: (projectKey: string, expanded: boolean) => commitExpansion(projectKey, expanded),
      toggleExpanded: (projectKey: string) =>
        commitExpansion(projectKey, !(store.getState().expanded.get(projectKey) ?? false)),
    };
  }
  async function boot(cap: NavigationCapability, epoch: number, client: NavigationClient): Promise<void> {
    if (client !== activeClient || epoch !== bootEpoch) return;
    const capabilityError = navigationCapabilityError(cap);
    if (capabilityError) {
      store.setState({
        mode: "error",
        capability: cap,
        attention: initialAttention,
        protocolError: capabilityError,
      });
      return;
    }
    const previous = store.getState();
    const generationChanged = !!revalidator && revalidator.generationID !== cap.generationId;
    store.setState({
      capability: cap,
      mode: "v3",
      clientGenerationID: cap.generationId,
      lastSequence: cap.sequence,
      manifest:
        generationChanged && previous.manifest
          ? provisionalForGeneration(previous.manifest, cap.generationId)
          : previous.manifest,
      resources: generationChanged
        ? new Map(
            [...previous.resources].map(([id, resource]) => [id, provisionalForGeneration(resource, cap.generationId)]),
          )
        : previous.resources,
      attention:
        previous.mode === "v3" && previous.clientGenerationID === cap.generationId
          ? previous.attention
          : initialAttention,
    });
    if (generationChanged) revalidator?.resetGeneration(cap.generationId);
    if (bootStartedEpoch === epoch) return;
    bootStartedEpoch = epoch;
    const manifest = await store
      .getState()
      .loadManifest()
      .catch(() => null);
    if (!manifest || epoch !== bootEpoch || client !== activeClient) return;
    // A reconnect can force the first manifest read while it is still in
    // flight. The revalidator owns the trailing retry, so consume that retry
    // before deciding that boot has no manifest to fan out from.
    if (manifest.error) {
      await store
        .getState()
        .loadManifest()
        .catch(() => null);
    }
  }

  async function fanOutManifestResources(manifest: NavigationManifest, epoch: number): Promise<void> {
    if (epoch !== bootEpoch || activeClient === null) return;
    const manifestKey = `${manifest.generation_id}:${manifest.revision}`;
    if (manifestFanout?.key === manifestKey) {
      await manifestFanout.promise;
      return;
    }
    const promise = hydrateManifestResources(manifest, epoch);
    manifestFanout = { key: manifestKey, promise };
    await promise;
  }

  async function hydrateManifestResources(manifest: NavigationManifest, epoch: number): Promise<void> {
    const jobs: Array<() => Promise<unknown>> = [];
    // The shared can-demand rule (#4958) decides demand, not the manifest
    // count, so a failed page is retried at fan-out (#5030).
    if (selectSectionCanDemand("live", store.getState())) jobs.push(() => store.getState().loadSection("live"));
    if (selectSectionCanDemand("needs_you", store.getState()))
      jobs.push(() => store.getState().loadSection("needs_you"));
    if (manifest.sections.pin_sections.count > 0) jobs.push(() => store.getState().loadPinCatalog());
    jobs.push(...nonemptyCatalogs(manifest).map((catalog) => () => store.getState().loadCatalog(catalog)));
    await runBounded(jobs, epoch);
    if (epoch !== bootEpoch || activeClient === null) return;
    const pinCatalog = store.getState().resources.get(keyID({ kind: "pin_catalog", offset: 0, limit: CATALOG_LIMIT }));
    const pinSections = (pinCatalog?.data as NavigationPinSectionCatalog | null)?.pin_sections ?? [];
    // Hydrate only visible/default-expanded projects. A small explicit worker
    // pool prevents a large catalog from monopolising the browser connection.
    const projects = selectProjectSummaries(store.getState());
    const pending = projects
      .filter((p) => {
        const expanded = store.getState().expanded;
        return expanded.get(projectNodeExpansionKey(p.key)) ?? expanded.get(p.key) ?? p.default_expanded;
      })
      .map((p) => p.key);
    await runBounded(
      [
        ...pinSections.filter((p) => p.count > 0).map((p) => () => store.getState().loadPinSection(p.id)),
        ...pending.map((project) => () => hydrateProject(project, epoch)),
      ],
      epoch,
    );
  }
  async function hydrateProject(projectKey: string, epoch: number): Promise<void> {
    // One staleness question, asked identically before and after the read: a
    // reset or a client replacement during the read leaves this hydration
    // owed to a store that has moved on, and so does navigation dropping out
    // of v3 under it.
    const stale = () => epoch !== bootEpoch || store.getState().mode !== "v3";
    if (stale()) return;
    const resource = await store
      .getState()
      .loadProject(projectKey)
      .catch(() => null);
    if (!resource?.data || resource.error || stale()) return;
    const project = resource.data;
    if (!isNavigationProjectResource(project)) {
      store.setState({ protocolError: new Error(`invalid navigation project ${projectKey}`) });
      return;
    }
  }
  async function runBounded(jobs: Array<() => Promise<unknown>>, epoch: number): Promise<void> {
    let cursor = 0;
    const worker = async () => {
      while (cursor < jobs.length && epoch === bootEpoch) {
        const job = jobs[cursor++];
        if (job) await job().catch(() => undefined);
      }
    };
    await Promise.all(Array.from({ length: Math.min(4, jobs.length) }, worker));
  }
  function init(client: NavigationClient, initialize?: InitializeResponse | NavigationCapability | null): () => void {
    if (activeClient === client && initialize === undefined) return () => {};
    const ownershipChanged = activeClient !== null && activeClient !== client;
    unsubs.forEach((u) => {
      u();
    });
    unsubs = [];
    if (ownershipChanged) {
      revalidator?.dispose();
      revalidator = null;
      clearClientOwnedState();
    }
    activeClient = client;
    bootEpoch++;
    manifestFanout = null;
    const epoch = bootEpoch;
    const ownedClient = client;
    const start = (info?: InitializeResponse | NavigationCapability | null) => {
      if (ownedClient !== activeClient || epoch !== bootEpoch) return;
      let cap: NavigationCapability | undefined;
      if (info && "navigation" in info) cap = info.navigation;
      else if (info && "version" in info) cap = info;
      if (!cap) {
        store.setState({
          mode: "error",
          attention: initialAttention,
          protocolError: new Error("navigation capability not available"),
        });
        return;
      }
      void boot(cap, epoch, ownedClient);
    };
    revalidator = new NavigationRevalidator();
    unsubs.push(
      revalidator.subscribe((state) => {
        if (ownedClient !== activeClient || epoch !== bootEpoch) return;
        publishResourceState(state);
        retireUnlistedPinSections(state);
        coordinateManifestState(state, epoch);
      }),
    );
    unsubs.push(
      client.onNotification((n) => {
        if (ownedClient !== activeClient || epoch !== bootEpoch) return;
        if (n.method === "evener/attention/changed") {
          store.setState({ attention: { changed: n.params.changed, summary: n.params.summary } });
          return;
        }
        if (n.method !== "evener/navigation/invalidated") return;
        const p = n.params as NavigationInvalidatedPayload;
        const s = store.getState();
        if (s.mode !== "v3" || p.generationId !== s.clientGenerationID || p.sequence <= s.lastSequence) {
          store.setState({ protocolError: new Error("navigation sequence or generation mismatch") });
          return;
        }
        const gap = isSequenceGap(s.lastSequence, p.sequence);
        store.setState({ lastSequence: p.sequence });
        if (revalidator) {
          if (gap) revalidator.force(revalidator.loadedKeys());
          else {
            p.targets.forEach((t) => {
              revalidator?.invalidate(t);
            });
            revalidator.forceLocations();
          }
        }
        revalidator?.notifyInvalidation(p);
      }),
    );
    unsubs.push(
      client.onReady((initialize) => {
        if (ownedClient !== activeClient || epoch !== bootEpoch) return;
        const cap = initialize.navigation;
        if (!cap) {
          store.setState({
            mode: "error",
            attention: initialAttention,
            protocolError: new Error("navigation capability not available"),
          });
          return;
        }
        const same = cap.version === 1 && revalidator?.generationID === cap.generationId;
        const reconnectError = navigationCapabilityError(cap);
        if (reconnectError) {
          store.setState({
            mode: "error",
            capability: cap,
            attention: initialAttention,
            protocolError: reconnectError,
          });
          return;
        }
        if (same) {
          const previousSequence = store.getState().lastSequence;
          if (cap.sequence < previousSequence) {
            store.setState({
              protocolError: new Error("navigation sequence moved backward within generation"),
            });
            return;
          }
          store.setState({
            capability: cap,
            mode: "v3",
            clientGenerationID: cap.generationId,
            lastSequence: cap.sequence,
          });
          if (cap.sequence > previousSequence) revalidator?.force(revalidator.loadedKeys());
          else {
            const retryable = [...(revalidator?.states().values() ?? [])]
              .filter((state) => !state.loading && (state.stale || state.error !== null))
              .map((state) => state.key);
            revalidator?.force(retryable);
          }
        } else start(initialize);
      }),
    );
    if (initialize) start(initialize);
    else
      void client
        .connect()
        .then((i) => {
          if (ownedClient !== activeClient || epoch !== bootEpoch) return;
          start(i);
        })
        .catch(() => {});
    return () => {
      if (activeClient === client) {
        unsubs.forEach((u) => {
          u();
        });
        unsubs = [];
        revalidator?.dispose();
        revalidator = null;
        activeClient = null;
        bootStartedEpoch = -1;
        manifestFanout = null;
        clearClientOwnedState();
      }
    };
  }
  async function awaitConvergence(
    invalidation: NavigationInvalidationWaiter,
    targets: NavigationInvalidationTarget[],
    opts: {
      timeoutMs?: number;
      settled?: () => boolean;
      /** Re-arm the waiter after an unrelated receipt (same predicate the
       * caller used for the initial waiter). Omit to keep first-receipt wins. */
      rearm?: () => NavigationInvalidationWaiter;
    } = {},
  ): Promise<void> {
    if (store.getState().mode !== "v3") {
      invalidation.cancel();
      return;
    }
    const visibleKeys = foregroundKeys();
    const timeoutMs = opts.timeoutMs ?? NAVIGATION_INVALIDATION_TIMEOUT_MS;
    const deadline = Date.now() + timeoutMs;
    const release = retainConvergenceLocations(visibleKeys);
    try {
      for (;;) {
        const remaining = deadline - Date.now();
        if (remaining <= 0) break;
        let timer: ReturnType<typeof setTimeout> | undefined;
        let payload: NavigationInvalidatedPayload | undefined;
        try {
          payload = await Promise.race([
            invalidation.promise,
            new Promise<undefined>((resolve) => {
              timer = setTimeout(() => resolve(undefined), remaining);
            }),
          ]);
        } catch (error) {
          // Generation reset rejects outstanding waiters: the reboot refetches
          // every loaded resource, which converges the caller's change. Client
          // replacement disposes the revalidator outright; the replacement
          // client reboots from scratch with the same effect. A waiter armed
          // while navigation was uninitialized rejects the same way: the mode
          // may have become v3 after arming, but there was never anything to
          // converge against and the mutation already committed.
          if (isGenerationMismatch(error) || isRevalidatorDisposed(error) || isNavigationNotInitialized(error)) return;
          throw error;
        } finally {
          if (timer !== undefined) clearTimeout(timer);
        }
        if (payload === undefined) break;
        await applyMutation({ generation_id: payload.generationId, targets: payload.targets }, visibleKeys);
        if (!opts.settled || !opts.rearm || opts.settled()) return;
        invalidation.cancel();
        invalidation = opts.rearm();
      }
      // The wait may have outlived navigation itself (teardown mid-shutdown):
      // without an initialized v3 store the fallback has nothing to converge
      // and its rejection would be a false failure for a committed mutation.
      if (store.getState().mode !== "v3") return;
      await applyMutation({ generation_id: store.getState().clientGenerationID, targets }, visibleKeys);
    } finally {
      release();
      invalidation.cancel();
    }
  }
  function reset(): void {
    bootEpoch++;
    unsubs.forEach((u) => {
      u();
    });
    unsubs = [];
    revalidator?.dispose();
    revalidator = null;
    activeClient = null;
    bootStartedEpoch = -1;
    manifestFanout = null;
    clearDemands();
    store.setState(navigationState());
  }

  return { ...store, init, acquireBackgroundLivePages, awaitConvergence, reset };
}

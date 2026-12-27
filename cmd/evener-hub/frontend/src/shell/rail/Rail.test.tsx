import type {
  ArchivedListParams,
  NavigationManifest,
  NavigationProjectMember,
  NavigationProjectResource,
  NavigationReadParams,
  NavigationSessionLocation,
  NavigationSessionSummary,
  NavigationSnapshot,
} from "@evener/appwire-client";
import { friendlyErrorMessage } from "@evener/appwire-client";
import {
  keyID,
  NAVIGATION_INVALIDATION_TIMEOUT_MS,
  type NormalizedResource,
  navigationOwnedContainerKey,
  navigationRootContainerKey,
  navigationViewScope,
  normalizedGraphFromSnapshot,
  type ResourceKey,
  type ResourceState,
  stateWord,
} from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { navigationInvalidatedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render as renderUI, screen, waitFor, within } from "@testing-library/react";
import type { ReactElement } from "react";
import { lazy } from "react";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { installMobileViewport } from "../../panes/session/testing/mobileViewport";
import { StubResizeObserver } from "../../resizeObserverTestUtils";
import {
  archivedListKey,
  archivedListStore,
  refreshLoadedArchivedLists,
  resetArchivedListStoreForTests,
} from "../../stores/archivedList";
import { setCacheChannelFactoryForTests } from "../../stores/cacheLifetime";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { selectSessionArchived } from "../../stores/navigation/selectors";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import {
  resetOutlineTranscriptSyncForTests,
  setOutlineArchivedReader,
  setTranscriptCachePortForTests,
} from "../../stores/outlineTranscriptSync";
import { prefsStore, resetPrefsStoreForTests } from "../../stores/prefs";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { MemoryTranscriptCachePort } from "../../stores/transcriptCachePort";
import buttonStyles from "../../widgets/button/button.module.css";
import { SHOW_DELAY_MS } from "../../widgets/hovercard/useFloatingLabel";
import { getToasts, resetToastStoreForTests } from "../../widgets/toast/store";
import { toastKinds } from "../../widgets/toast/toastTestUtils";
import { hoverForTooltip } from "../../widgets/tooltip/tooltipTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../activitybar/activitySidebarStore";
import { ClientProvider } from "../clientContext";
import { MobilePanel } from "../mobile/MobilePanel";
import { NavigationChromeProvider } from "../navigationChrome";
import { registerPaneForTests } from "../paneRegistry";
import { FINE_HOVER_POINTER_QUERY, MOBILE_QUERY, resetMobileViewportForTests, TABLET_QUERY } from "../useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { archiveSessionIdentity, Rail } from "./Rail";
import railStyles from "./Rail.module.css";
import { ARCHIVED_SECTION_KEY, EXPANSION_STORAGE_KEY, loadExpansion, PROJECTS_SECTION_KEY } from "./railExpansion";
import { RailCreateActionProvider } from "./railHeaderAction";
import * as railNodeExports from "./railNodes";
import { projectNodes } from "./railNodes";
import { RailRenderObserver } from "./railRenderObserver";
import { adaptNavigationResources } from "./railResources";

function summary(overrides: Partial<NavigationSessionSummary> = {}): NavigationSessionSummary {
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
  };
}
class ArchiveRecordingPort extends MemoryTranscriptCachePort {
  readonly calls: Array<{ refs: readonly string[]; archived: boolean }> = [];
  override async setSessionArchived(_hubScope: string, refs: readonly string[], archived: boolean): Promise<void> {
    this.calls.push({ refs, archived });
  }
}
function manifest(overrides: Partial<NavigationManifest> = {}): NavigationManifest {
  return {
    generation_id: "g1",
    revision: 1,
    sources: [],
    attentionSummary: { needsYou: 0, error: 0, working: 0 },
    sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
    ...overrides,
  };
}
function emptyManifest(): NavigationManifest {
  return manifest({
    sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 0 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  });
}
// The read parameters that address `key`, so wireSnapshot can build the graph
// the hub would have sent for it.
function readParamsFor(key: ResourceKey): NavigationReadParams {
  const v3 = { representationVersion: 3 as const };
  switch (key.kind) {
    case "manifest":
      return { resource: "manifest", ...v3 };
    case "section":
      return { resource: "section", ...v3, section: key.section, offset: key.offset, limit: key.limit };
    case "pin_catalog":
      return { resource: "pin_catalog", ...v3, offset: key.offset, limit: key.limit };
    case "pin_section":
      return { resource: "pin_section", ...v3, sectionId: key.sectionId, offset: key.offset, limit: key.limit };
    case "catalog":
      return { resource: "catalog", ...v3, catalog: key.catalog, offset: key.offset, limit: key.limit };
    case "project":
      return {
        resource: "project",
        ...v3,
        projectKey: key.projectKey,
        ...(key.catalog ? { catalog: key.catalog } : {}),
        ...(key.sortKey ? { sortKey: key.sortKey } : {}),
      };
    case "project_page":
      return {
        resource: "project_page",
        projectKey: key.projectKey,
        ...(key.catalog ? { catalog: key.catalog } : {}),
        tier: key.tier,
        offset: key.offset,
        limit: key.limit,
        ...v3,
        ...(key.sortKey ? { sortKey: key.sortKey } : {}),
      };
    case "location":
      return { resource: "location", ...v3, ref: key.ref };
  }
}

// wireSnapshot leaves a project's per-tier remaining counts at zero; the seeded
// data's counts are what the hub would have sent.
function projectRemaining(metadata: NavigationSnapshot["metadata"], data: unknown): NavigationSnapshot["metadata"] {
  const tiers = data as Partial<Record<"current" | "recent" | "archived", { remaining?: number }>>;
  return {
    ...(metadata as Record<string, unknown>),
    current_remaining: tiers.current?.remaining ?? 0,
    recent_remaining: tiers.recent?.remaining ?? 0,
    archived_remaining: tiers.archived?.remaining ?? 0,
  };
}

// A resource as the navigation store holds it after a decoded snapshot: the
// seeded data plus the normalized graph the rail reads.
function resource<T>(key: ResourceKey, data: T): ResourceState<T> {
  const state = rawResource(key, data);
  // A failed or gone read carries no data and, as in the store, no graph.
  if (key.kind === "manifest" || data === null) return state;
  const wire = wireSnapshot(readParamsFor(key), data).data as NavigationSnapshot;
  const snapshot = key.kind === "project" ? { ...wire, metadata: projectRemaining(wire.metadata, data) } : wire;
  return {
    ...state,
    normalized: {
      key,
      graph: normalizedGraphFromSnapshot(snapshot),
      version: { generationId: "g1", revision: 1, etag: "e" },
      presence: "present",
    },
  };
}
function rawResource<T>(key: ResourceKey, data: T): ResourceState<T> {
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
    generationID: "g1",
  };
}
function deferred<T>() {
  let resolve!: (value: T | PromiseLike<T>) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise;
    reject = rejectPromise;
  });
  return { promise, resolve, reject };
}
function installState(resources: ResourceState[] = [], m = manifest()) {
  navigationStore.setState({
    mode: "v3",
    capability: { version: 1, generationId: "g1", sequence: 1, readVersions: [3] },
    clientGenerationID: "g1",
    manifest: resource({ kind: "manifest" }, m) as ResourceState<NavigationManifest>,
    resources: new Map(resources.map((entry) => [keyID(entry.key), entry])),
    visibleResourceKeys: new Set(resources.map((entry) => keyID(entry.key))),
    // The browser store reads the port when it is built; a test's seeded
    // localStorage is what that build would have read.
    expanded: loadExpansion(),
    attention: { changed: [], summary: m.attentionSummary },
    loadManifest: vi.fn(),
    loadSection: vi.fn(),
    loadCatalog: vi.fn(),
    loadPinCatalog: vi.fn(),
    loadPinSection: vi.fn(),
    loadProject: vi.fn(),
    loadProjectPage: vi.fn(),
    lookupLocation: vi.fn(),
  });
}
function sectionResource(section: "live" | "needs_you", rows: NavigationSessionSummary[], remaining = 0) {
  return resource(
    { kind: "section", section, offset: 0, limit: 50 },
    { generation_id: "g1", revision: 1, sessions: rows, remaining, truncated: false },
  );
}
function projectResource(
  key: string,
  rows: NavigationSessionSummary[],
  remaining = 0,
): ResourceState<NavigationProjectResource> {
  return resource(
    { kind: "project", projectKey: key },
    {
      generation_id: "g1",
      revision: 1,
      key,
      current: { sessions: rows, remaining },
      recent: { sessions: [], remaining: 0 },
      archived: { sessions: [], remaining: 0 },
      truncated: false,
    },
  );
}
function locationResource(
  ref: string,
  projectKey: string,
  tier: string,
  archived: boolean,
): ResourceState<NavigationSessionLocation> {
  return rawResource(
    { kind: "location", ref },
    {
      generation_id: "g1",
      revision: 1,
      ref,
      top_level_ref: ref,
      top_level: true,
      project_key: projectKey,
      tier,
      session: summary({ ref, archived }),
    },
  );
}
function revealLocationResource(
  ref: string,
  location: Partial<NavigationSessionLocation> = {},
  sessionOverrides: Partial<NavigationSessionSummary> = {},
): ResourceState<NavigationSessionLocation> {
  return resource(
    { kind: "location", ref },
    {
      generation_id: "g1",
      revision: 1,
      ref,
      top_level_ref: ref,
      top_level: true,
      ...location,
      session: summary({ ref, ...sessionOverrides }),
    },
  );
}
function catalogResource(
  projects: Array<{
    key: string;
    name: string;
    session_count: number;
    default_expanded?: boolean;
    is_archived?: boolean;
    sources?: string[];
    members?: NavigationProjectMember[];
    working_dir?: string;
  }>,
) {
  return resource(
    { kind: "catalog", catalog: "projects", offset: 0, limit: 100 },
    { generation_id: "g1", revision: 1, projects, remaining: 0 },
  );
}

function normalizedResource<T>(key: ResourceKey, data: T, snapshot: NavigationSnapshot): ResourceState<T> {
  const normalized: NormalizedResource = {
    key,
    graph: normalizedGraphFromSnapshot(snapshot),
    version: { generationId: "g1", revision: 1, etag: "e" },
    presence: "present",
  };
  return { ...resource(key, data), normalized };
}

function scopedEntityKey(key: ResourceKey, digit: string): string {
  return `${navigationViewScope(key)}/entity/${digit.repeat(64)}`;
}

function sessionEntity(key: string, row: NavigationSessionSummary) {
  return { key, kind: "session", value: row } as const;
}

function childContainer(entityKey: string) {
  return {
    key: navigationOwnedContainerKey(entityKey, "children"),
    owner: { kind: "entity" as const, entityKey, slot: "children" },
    children: [],
  };
}

function graphProjectResource(
  projectKey: string,
  projectDigit: string,
  sessionDigit: string,
  session: NavigationSessionSummary,
) {
  const key = { kind: "project", projectKey } as const;
  const projectEntityKey = scopedEntityKey(key, projectDigit);
  const sessionKey = scopedEntityKey(key, sessionDigit);
  return normalizedResource(
    key,
    {
      generation_id: "g1",
      revision: 1,
      key: projectKey,
      current: { sessions: [session], remaining: 0 },
      recent: { sessions: [], remaining: 0 },
      archived: { sessions: [], remaining: 0 },
      truncated: false,
    },
    {
      metadata: { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
      entities: [
        { key: projectEntityKey, kind: "project", value: { key: projectKey } },
        sessionEntity(sessionKey, session),
      ],
      containers: [
        ...(["current", "recent", "archived"] as const).map((tier) => ({
          key: navigationOwnedContainerKey(projectEntityKey, tier),
          owner: { kind: "entity" as const, entityKey: projectEntityKey, slot: tier },
          children: tier === "current" ? [sessionKey] : [],
        })),
        childContainer(sessionKey),
      ],
    },
  );
}

function render(ui: ReactElement, client = new FakeClient()) {
  return renderUI(ui, { wrapper: ({ children }) => <ClientProvider client={client}>{children}</ClientProvider> });
}

/** The disclosure button inside the heading named `name` - the rail's section
 * fold, the same control however the section is authored. */
function sectionDisclosure(name: string | RegExp): HTMLElement {
  const heading = screen.getByRole("heading", { name });
  return within(heading).getByRole("button", { name });
}

/** The <section> a heading owns - so a row-name assertion can't be satisfied
 * by the same text appearing in some unrelated section's row gloss. */
function sectionRoot(name: string | RegExp): HTMLElement {
  const section = screen.getByRole("heading", { name }).closest("section");
  if (!section) throw new Error(`no section for ${String(name)}`);
  return section;
}

/** jsdom implements no scrollIntoView at all, so any reveal that reaches its
 * row throws unless the page stubs it. Returns the restore. */
function stubScrollIntoView(): () => void {
  const original = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollIntoView");
  if (!original) {
    Object.defineProperty(HTMLElement.prototype, "scrollIntoView", {
      configurable: true,
      value: () => undefined,
      writable: true,
    });
  }
  const scroll = vi.spyOn(HTMLElement.prototype, "scrollIntoView").mockImplementation(() => undefined);
  return () => {
    scroll.mockRestore();
    if (original) Object.defineProperty(HTMLElement.prototype, "scrollIntoView", original);
    else delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
  };
}

// Session activation places the session pane in the press's own tick (the
// rail's row kind carries its top-level placement), so the suite needs the
// pane type the app's import graph registers. Tests that need a different
// pane descriptor still install and restore their own.
let restoreSessionPane: () => void;
beforeAll(() => {
  restoreSessionPane = registerPaneForTests({
    id: "session",
    title: () => "Session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  });
});
afterAll(() => {
  restoreSessionPane();
});

beforeEach(() => {
  // The store reads expansion from the browser port when it resets; clear
  // storage first so one test's folds cannot seed the next one's.
  localStorage.clear();
  resetConnectionStoreForTests();
  resetNavigationStoreForTests();
  resetToastStoreForTests();
  resetWorkspaceStoreForTests();
});
afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetOutlineTranscriptSyncForTests();
  vi.unstubAllGlobals();
});

// Recent activity is opt-in: the rail joins a project's root rows and its
// loaded pages, then orders the lot by the reader's choice. A hub without the
// navigationProjectSort feature still gets the local order, and never sees a
// sortKey it would reject.
describe("project session order", () => {
  const stamped = (sessionID: string, title: string, created: string, updated: string): NavigationSessionSummary =>
    summary({ ref: `local:${sessionID}`, session_id: sessionID, title, created_at: created, updated_at: updated });
  const older = stamped("old", "Older", "2026-01-01T00:00:00Z", "2026-11-10T00:00:00Z");
  const middle = stamped("mid", "Middle", "2026-03-01T00:00:00Z", "2026-11-05T00:00:00Z");
  const newer = stamped("new", "Newer", "2026-06-01T00:00:00Z", "2026-06-01T00:00:00Z");
  const projectRows = (key: string, rows: NavigationSessionSummary[], remaining = 0, sortKey?: "lastActivity") =>
    resource(
      { kind: "project", projectKey: key, ...(sortKey ? { sortKey } : {}) },
      {
        generation_id: "g1",
        revision: 1,
        key,
        current: { sessions: rows, remaining },
        recent: { sessions: [], remaining: 0 },
        archived: { sessions: [], remaining: 0 },
        truncated: false,
      },
    );
  const pageRows = (
    projectKey: string,
    offset: number,
    rows: NavigationSessionSummary[],
    remaining = 0,
    sortKey?: "lastActivity",
  ) =>
    resource(
      { kind: "project_page", projectKey, tier: "current", offset, limit: 50, ...(sortKey ? { sortKey } : {}) },
      {
        generation_id: "g1",
        revision: 1,
        key: projectKey,
        tier: "current",
        offset,
        sessions: rows,
        remaining,
        truncated: false,
      },
    );
  const renderedRefs = () =>
    [...document.querySelectorAll<HTMLElement>("[data-session-ref]")].map((row) =>
      row.getAttribute("data-session-ref"),
    );

  // The order is a preference the whole rail reads, so a test that leaves it
  // on recent activity would reorder every later suite's rows. The rail goes
  // first: a preference write under a mounted rail is a render outside act.
  afterEach(() => {
    cleanup();
    resetPrefsStoreForTests();
  });

  test("recent activity orders rows loaded from a project page together with the root's", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    const rootRows = Array.from({ length: 50 }, (_, index) =>
      stamped(`root-${index}`, `Root ${index}`, "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"),
    );
    const overflow = [
      stamped("page-a", "Page A", "2026-02-01T00:00:00Z", "2026-12-02T00:00:00Z"),
      stamped("page-b", "Page B", "2026-02-02T00:00:00Z", "2026-12-01T00:00:00Z"),
    ];
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 52 }]),
      projectRows("p", rootRows, 2),
      pageRows("p", 50, overflow),
    ]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    const refs = renderedRefs();
    expect(refs).toHaveLength(52);
    expect(refs.slice(0, 2)).toEqual(["local:page-a", "local:page-b"]);
  });

  test("a hub advertising navigationProjectSort loads the project under recent activity", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([catalogResource([{ key: "p", name: "Proj", session_count: 1 }])]);
    navigationStore.setState({ loadProject });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledWith("p", "lastActivity");
  });

  test("an older hub keeps the default project read while the rail orders locally", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 3 }]),
      projectRows("p", [older, newer, middle]),
    ]);
    navigationStore.setState({ loadProject });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(loadProject).not.toHaveBeenCalled();
    expect(renderedRefs()).toEqual(["local:old", "local:mid", "local:new"]);
  });

  test("an expanded project already read under the default order still asks for recent activity", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 3, default_expanded: true }]),
      projectRows("p", [older, newer, middle]),
    ]);
    navigationStore.setState({ loadProject });
    render(<Rail />);
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledWith("p", "lastActivity");
  });

  test("an overflow page continues the recent-activity order its root started", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    const loadProjectPage = vi.fn().mockResolvedValue(undefined);
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 3 }]),
      // The hub advertises the feature, so the root the rail renders is the
      // one read under recent activity.
      projectRows("p", [older, newer, middle], 2, "lastActivity"),
    ]);
    navigationStore.setState({ loadProjectPage });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    fireEvent.click(screen.getByText("+2 older"));
    await act(async () => undefined);
    expect(loadProjectPage).toHaveBeenCalledTimes(1);
    const [projectKey, tier, , , sortKey] = loadProjectPage.mock.calls[0] ?? [];
    expect([projectKey, tier, sortKey]).toEqual(["p", "current", "lastActivity"]);
  });

  test("a reveal under recent activity lands on the project when the sorted root omits the row", async () => {
    const restoreScroll = stubScrollIntoView();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    // Recent-activity order ranks the revealed session past the root's rows,
    // so the row it names never renders.
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 3 }]),
      projectRows("p", [older, newer, middle], 0, "lastActivity"),
      resource(
        { kind: "location", ref: "local:absent" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:absent",
          top_level_ref: "local:absent",
          top_level: true,
          project_key: "p",
          tier: "current",
          session: summary({ ref: "local:absent", title: "Absent row" }),
        },
      ),
    ]);
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="local:absent" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(consumed).toHaveBeenCalledTimes(1);
      const projectRow = document.querySelector<HTMLElement>('[data-project-key="p"]');
      expect(projectRow).not.toBeNull();
      const scroll = HTMLElement.prototype.scrollIntoView as unknown as { mock: { instances: HTMLElement[] } };
      expect(scroll.mock.instances.at(-1)).toBe(projectRow);
    } finally {
      restoreScroll();
    }
  });

  test("an overflow activation during a sort change continues the order the rail switches to", async () => {
    prefsStore.setState({ projectSessionOrder: "createdAt" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    const loadProjectPage = vi.fn(
      async (
        projectKey: string,
        _tier: "current",
        offset: number,
        _limit: number,
        sortKey?: "lastActivity",
      ): Promise<never> => {
        const page = pageRows(projectKey, offset, [middle], 0, sortKey);
        act(() => {
          navigationStore.setState((state) => ({
            resources: new Map([...state.resources, [keyID(page.key), page]]),
          }));
        });
        return undefined as never;
      },
    );
    // The preferred root arrives a row shorter than the default one, so its
    // continuation is not the offset the overflow row was built against.
    const preferred = projectRows("p", [older], 3, "lastActivity");
    let release: () => void = () => undefined;
    const arriving = new Promise<void>((resolve) => {
      release = resolve;
    });
    const loadProject = vi.fn(() =>
      arriving.then(() => {
        act(() => {
          navigationStore.setState((state) => ({
            resources: new Map([...state.resources, [keyID(preferred.key), preferred]]),
          }));
        });
        return preferred;
      }),
    );
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 4 }]),
      projectRows("p", [newer, older], 2),
    ]);
    navigationStore.setState({ loadProject, loadProjectPage });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);

    act(() => prefsStore.setState({ projectSessionOrder: "lastActivity" }));
    fireEvent.click(screen.getByText("+2 older"));
    await act(async () => {
      release();
      await arriving;
    });
    await act(async () => undefined);

    expect(loadProjectPage).toHaveBeenCalledTimes(1);
    expect(loadProjectPage).toHaveBeenCalledWith("p", "current", 1, 2, "lastActivity");
    // The page the request named arrives under the same order and joins the
    // root's row exactly once.
    expect(renderedRefs()).toEqual(["local:old", "local:mid"]);
  });

  test("an overflow activation while switching back continues the newest-created root", async () => {
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    const loadProjectPage = vi.fn().mockResolvedValue(undefined);
    // The newest-created root arrives a row longer than the activity-ordered
    // one, so the page continues that root rather than the row on screen.
    const preferred = projectRows("p", [newer, older], 2);
    let release: () => void = () => undefined;
    const arriving = new Promise<void>((resolve) => {
      release = resolve;
    });
    const loadProject = vi.fn(() =>
      arriving.then(() => {
        act(() => {
          navigationStore.setState((state) => ({
            resources: new Map([...state.resources, [keyID(preferred.key), preferred]]),
          }));
        });
        return preferred;
      }),
    );
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 2 }]),
      projectRows("p", [older], 1, "lastActivity"),
    ]);
    navigationStore.setState({ loadProject, loadProjectPage });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);

    act(() => prefsStore.setState({ projectSessionOrder: "createdAt" }));
    fireEvent.click(screen.getByText("+1 older"));
    await act(async () => {
      release();
      await arriving;
    });
    await act(async () => undefined);

    expect(loadProject).toHaveBeenCalledWith("p");
    expect(loadProjectPage).toHaveBeenCalledWith("p", "current", 2, 1);
  });

  test("an activity-ordered page joins the activity-ordered root exactly once", async () => {
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 4 }]),
      projectRows("p", [older, newer], 2, "lastActivity"),
      // The page repeats a row the root already holds.
      pageRows("p", 2, [middle, older], 0, "lastActivity"),
    ]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(renderedRefs()).toEqual(["local:old", "local:mid", "local:new"]);
  });

  test("a page read under another order does not join the selected order's root", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "createdAt" });
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 2 }]),
      projectRows("p", [older, newer]),
      // The reader paged this project while recent activity was selected; the
      // newest-created order starts from its own root and pages.
      pageRows("p", 2, [middle], 0, "lastActivity"),
    ]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(renderedRefs()).toEqual(["local:new", "local:old"]);
  });

  test("switching to newest created keeps the loaded rows until its root arrives", async () => {
    resetPrefsStoreForTests();
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 1 }]),
      projectRows("p", [older], 0, "lastActivity"),
    ]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(renderedRefs()).toEqual(["local:old"]);
    act(() => prefsStore.setState({ projectSessionOrder: "createdAt" }));
    await act(async () => undefined);
    expect(renderedRefs()).toEqual(["local:old"]);
  });

  test("switching the order reorders a loaded project without refetching it", async () => {
    resetPrefsStoreForTests();
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 3 }]),
      projectRows("p", [older, newer, middle]),
    ]);
    navigationStore.setState({ loadProject });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(renderedRefs()).toEqual(["local:new", "local:mid", "local:old"]);

    act(() => prefsStore.setState({ projectSessionOrder: "lastActivity" }));

    expect(renderedRefs()).toEqual(["local:old", "local:mid", "local:new"]);
    expect(loadProject).not.toHaveBeenCalled();
  });
});

describe("Live session order", () => {
  beforeEach(() => {
    resetPrefsStoreForTests();
  });
  afterEach(() => {
    resetPrefsStoreForTests();
  });

  test("the Live heading control orders each band by the selected session order", () => {
    const oldCreated = summary({
      ref: "local:old",
      session_id: "old",
      title: "Old",
      state: "awaiting",
      ask_pending: true,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-11-01T00:00:00Z",
    });
    const newCreated = summary({
      ref: "local:new",
      session_id: "new",
      title: "New",
      state: "awaiting",
      ask_pending: true,
      created_at: "2026-06-01T00:00:00Z",
      updated_at: "2026-06-01T00:00:00Z",
    });
    installState(
      [sectionResource("live", [oldCreated, newCreated]), sectionResource("needs_you", [oldCreated, newCreated])],
      manifest({ sections: { live: { count: 2 }, needs_you: { count: 2 }, pin_sections: { count: 0 } } }),
    );
    render(<Rail />);
    const live = sectionRoot("Live");
    const sort = within(live).getByRole("button", { name: "Sort Live sessions" });
    expect(screen.getByRole("heading", { name: "Live" }).parentElement?.contains(sort)).toBe(true);
    const refs = () =>
      [...live.querySelectorAll<HTMLElement>("[data-session-ref]")].map((row) => row.getAttribute("data-session-ref"));
    expect(refs()).toEqual(["local:new", "local:old"]);

    fireEvent.click(sort);
    const options = within(screen.getByRole("radiogroup")).getAllByRole("radio");
    expect(options[0]?.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(options[1] as HTMLElement);
    expect(prefsStore.getState().liveSessionOrder).toBe("lastActivity");
    expect(refs()).toEqual(["local:old", "local:new"]);
  });
});

describe("resource-backed Rail", () => {
  test("static section labels use the canonical eyebrow recipe without uppercasing authored pin names", () => {
    const name = "Research notes to revisit";
    installState([
      sectionResource("live", [summary()]),
      catalogResource([{ key: "p", name: "Project", session_count: 1 }]),
      projectResource("p", [summary()]),
      resource(
        { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
        { projects: [{ key: "old", name: "Old project", session_count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "notes", name, count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "notes", offset: 0, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: [summary({ ref: "local:pinned" })], remaining: 0 },
      ),
    ]);
    render(<Rail />);
    // A static label is set in the Eyebrow inside its disclosure; an authored
    // pin name is the disclosure's own bare text, so it keeps its casing.
    for (const label of ["Live", "Projects", "Archived sessions"]) {
      const disclosure = within(screen.getByRole("heading", { name: new RegExp(label) })).getByRole("button");
      expect(disclosure.firstChild?.nodeType).toBe(Node.ELEMENT_NODE);
      expect(disclosure.firstChild?.contains(disclosure.querySelector("svg"))).toBe(false);
    }
    const authored = screen.getByRole("heading", { name });
    const disclosure = within(authored).getByRole("button", { name });
    expect(disclosure.firstChild?.nodeType).toBe(Node.TEXT_NODE);
    expect(disclosure.textContent).toContain(name);
    const expanded = disclosure.getAttribute("aria-expanded");
    disclosure.focus();
    fireEvent.click(disclosure);
    expect(disclosure.getAttribute("aria-expanded")).not.toBe(expanded);
    expect(document.activeElement).toBe(disclosure);
  });

  // The clock's subscription boundary. effectiveSessionState runs on every
  // SessionRow render, so counting it pins whether a tick woke the memoized row
  // or only its stamp - the boundary the row's own comment claims.
  test("a clock tick wakes only the age stamp, not the row around it", () => {
    vi.useFakeTimers();
    try {
      const start = Date.parse("2026-02-01T12:00:00Z");
      vi.setSystemTime(start);
      installState([
        sectionResource("live", [
          summary({
            ref: "local:idle",
            title: "Idle row",
            state: "idle",
            updated_at: new Date(start - 1_000).toISOString(),
          }),
        ]),
      ]);
      const rowBody = vi.spyOn(railNodeExports, "effectiveSessionState");
      render(<Rail />);
      expect(screen.getByTestId("rail-row-time").textContent).toBe("now");
      const atRest = rowBody.mock.calls.length;
      // The spy was live for the initial render (the row really did render
      // through it), so a tick's count staying put means the row stayed asleep.
      expect(atRest).toBeGreaterThan(0);
      act(() => {
        vi.advanceTimersByTime(60_000);
      });
      // The stamp advanced...
      expect(screen.getByTestId("rail-row-time").textContent).toBe("1m");
      // ...while the row it lives in never re-rendered.
      expect(rowBody.mock.calls.length).toBe(atRest);
    } finally {
      vi.restoreAllMocks();
      vi.useRealTimers();
    }
  });

  // One comparable section of every kind the rail renders: a global tier
  // (Live), an authored pin section, both project catalogs, and the archived
  // tier - so a single assertion loop covers every heading.
  function sectionFoldResources(): ResourceState[] {
    return [
      sectionResource("live", [summary({ ref: "local:live", title: "Live row" })]),
      catalogResource([{ key: "p", name: "Proj", session_count: 1 }]),
      projectResource("p", [summary({ ref: "local:proj", title: "Project row" })]),
      resource(
        { kind: "catalog", catalog: "test_runs", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "tr", name: "Test run", session_count: 0 }],
          remaining: 0,
        },
      ),
      resource(
        { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "old", name: "Old project", session_count: 1 }],
          remaining: 0,
        },
      ),
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "notes", name: "Notes", count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "notes", offset: 0, limit: 50 },
        {
          generation_id: "g1",
          revision: 1,
          sessions: [summary({ ref: "local:pinned", title: "Pinned row" })],
          remaining: 0,
        },
      ),
    ];
  }

  // Every heading is a fold, not just the archived one, and the chevron sits
  // AFTER the title - matching RailRow's own trailing row chevrons rather than
  // the leading position the pinned and archived disclosures used to have.
  test("every section heading carries a disclosure whose chevron trails the title", () => {
    installState(sectionFoldResources());
    render(<Rail />);

    for (const name of ["Live", "Notes", "Projects", /Archived sessions/] as const) {
      const disclosure = sectionDisclosure(name);
      const chevron = disclosure.querySelector("svg");
      expect(chevron).toBeTruthy();
      expect(disclosure.firstChild).not.toBe(chevron);
      expect(disclosure.firstChild?.contains(chevron)).toBe(false);
      expect(disclosure.lastElementChild).toBe(chevron);
    }
  });

  test("section folds hide their rows and remember that across a remount", () => {
    installState(sectionFoldResources());
    const first = render(<Rail />);

    expect(sectionDisclosure("Live").getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(sectionDisclosure("Live"));
    expect(sectionDisclosure("Live").getAttribute("aria-expanded")).toBe("false");
    expect(within(sectionRoot("Live")).queryByText("Live row")).toBeNull();

    fireEvent.click(sectionDisclosure("Projects"));
    expect(within(sectionRoot("Projects")).queryByText("Proj")).toBeNull();

    // Archived starts collapsed and opens on click, like today.
    expect(sectionDisclosure(/Archived sessions/).getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(sectionDisclosure(/Archived sessions/));
    expect(within(sectionRoot(/Archived sessions/)).getByText("Old project")).toBeTruthy();

    first.unmount();
    render(<Rail />);

    expect(sectionDisclosure("Live").getAttribute("aria-expanded")).toBe("false");
    expect(within(sectionRoot("Live")).queryByText("Live row")).toBeNull();
    expect(within(sectionRoot("Projects")).queryByText("Proj")).toBeNull();
    expect(sectionDisclosure(/Archived sessions/).getAttribute("aria-expanded")).toBe("true");
    expect(within(sectionRoot(/Archived sessions/)).getByText("Old project")).toBeTruthy();
  });

  test("a section fold reads the navigation store's expansion, not a second storage snapshot", () => {
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ "section:projects": true }));
    installState(sectionFoldResources());
    // The store is the one owner: a value it holds wins over the stale blob.
    navigationStore.setState({ expanded: new Map([["section:projects", false]]) });

    render(<Rail />);

    expect(sectionDisclosure("Projects").getAttribute("aria-expanded")).toBe("false");
  });

  test("toggling a row persists the store's whole expansion map, not a second snapshot", () => {
    installState(sectionFoldResources());
    navigationStore.setState({ expanded: new Map([["section:projects", false]]) });

    render(<Rail />);
    fireEvent.click(sectionDisclosure("Live"));

    expect([...loadExpansion()]).toEqual([
      ["section:projects", false],
      ["section:live", false],
    ]);
    expect([...navigationStore.getState().expanded]).toEqual([
      ["section:projects", false],
      ["section:live", false],
    ]);
  });

  // A section fold must not break the /project reveal: the row it asks for can
  // be sitting inside a section the reader folded away.
  test("a reveal opens the Live section it lands in", async () => {
    const originalScroll = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollIntoView");
    if (!originalScroll) {
      Object.defineProperty(HTMLElement.prototype, "scrollIntoView", {
        configurable: true,
        value: () => undefined,
        writable: true,
      });
    }
    const scroll = vi.spyOn(HTMLElement.prototype, "scrollIntoView").mockImplementation(() => undefined);
    installState([
      sectionResource("live", [summary({ ref: "local:target", title: "Target row" })]),
      resource(
        { kind: "location", ref: "local:target" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:target",
          top_level_ref: "local:target",
          top_level: true,
          tier: "live",
          session: summary({ ref: "local:target", title: "Target row" }),
        },
      ),
    ]);
    const consumed = vi.fn();
    try {
      const view = render(<Rail />);
      fireEvent.click(sectionDisclosure("Live"));
      expect(within(sectionRoot("Live")).queryByText("Target row")).toBeNull();
      view.rerender(<Rail revealTarget="local:target" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(sectionDisclosure("Live").getAttribute("aria-expanded")).toBe("true");
      expect(within(sectionRoot("Live")).getByText("Target row")).toBeTruthy();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      scroll.mockRestore();
      if (originalScroll) Object.defineProperty(HTMLElement.prototype, "scrollIntoView", originalScroll);
      else delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
    }
  });

  test("a reveal opens the Projects section it lands in", async () => {
    const restoreScroll = stubScrollIntoView();
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ "section:projects": false, "projectnode:p": true }));
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 1 }]),
      projectResource("p", [summary({ ref: "local:target", title: "Target row" })]),
      resource(
        { kind: "location", ref: "local:target" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:target",
          top_level_ref: "local:target",
          top_level: true,
          project_key: "p",
          tier: "current",
          session: summary({ ref: "local:target", title: "Target row" }),
        },
      ),
    ]);
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="local:target" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(sectionDisclosure("Projects").getAttribute("aria-expanded")).toBe("true");
      expect(within(sectionRoot("Projects")).getByText("Target row")).toBeTruthy();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      restoreScroll();
    }
  });

  test("a reveal opens a pinned section it lands in", async () => {
    const restoreScroll = stubScrollIntoView();
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ "pinsection:pins": false }));
    installState([
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "pins", name: "Pins", count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 },
        {
          generation_id: "g1",
          revision: 1,
          sessions: [summary({ ref: "pin-ref", title: "Pinned row" })],
          remaining: 0,
        },
      ),
      resource(
        { kind: "location", ref: "pin-ref" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "pin-ref",
          top_level_ref: "pin-ref",
          top_level: true,
          pin_section_id: "pins",
          session: summary({ ref: "pin-ref" }),
        },
      ),
    ]);
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="pin-ref" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(sectionDisclosure("Pins").getAttribute("aria-expanded")).toBe("true");
      expect(within(sectionRoot("Pins")).getByText("Pinned row")).toBeTruthy();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      restoreScroll();
    }
  });

  // The fold a project is revealed in and the catalog that carries it must
  // come from one decision: a legacy test_runs summary renders in Projects,
  // while its page still comes from the test_runs catalog. The catalog and
  // the project root are left unloaded so the reveal reaches the request path
  // instead of finding the row already rendered.
  test("a reveal of a legacy test-run project opens Projects and loads its source catalog", async () => {
    const loadCatalog = vi.fn().mockResolvedValue(undefined);
    const loadProject = vi.fn().mockResolvedValue(undefined);
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ [PROJECTS_SECTION_KEY]: false }));
    installState([
      resource(
        { kind: "catalog", catalog: "test_runs", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "tr", name: "Test run", session_count: 1 }],
          remaining: 0,
        },
      ),
      resource(
        { kind: "location", ref: "local:target" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:target",
          top_level_ref: "local:target",
          top_level: true,
          project_key: "tr",
          tier: "current",
          session: summary({ ref: "local:target", title: "Target row" }),
        },
      ),
    ]);
    navigationStore.setState({ loadCatalog, loadProject });
    render(<Rail revealTarget="local:target" />);
    await act(async () => undefined);
    expect(navigationStore.getState().expanded.get(PROJECTS_SECTION_KEY)).toBe(true);
    expect(loadCatalog).toHaveBeenCalledWith("test_runs");
    expect(loadProject).toHaveBeenCalledWith("tr");
  });

  test("a reveal of an archived project opens Archived sessions and loads its catalog", async () => {
    const loadCatalog = vi.fn().mockResolvedValue(undefined);
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([
      resource(
        { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "old", name: "Old project", session_count: 1 }],
          remaining: 0,
        },
      ),
      resource(
        { kind: "location", ref: "local:target" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:target",
          top_level_ref: "local:target",
          top_level: true,
          project_key: "old",
          session: summary({ ref: "local:target" }),
        },
      ),
    ]);
    navigationStore.setState({ loadCatalog, loadProject });
    render(<Rail revealTarget="local:target" />);
    await act(async () => undefined);
    expect(sectionDisclosure(/Archived sessions/).getAttribute("aria-expanded")).toBe("true");
    expect(loadCatalog).toHaveBeenCalledWith("archived_projects");
    expect(loadProject).toHaveBeenCalledWith("old");
  });

  const revealVisibleCases = [
    {
      name: "a reveal opens the Projects section it lands in",
      expansion: { "section:projects": false, "projectnode:p": true },
      resources: [
        catalogResource([{ key: "p", name: "Proj", session_count: 1 }]),
        projectResource("p", [summary({ ref: "local:target", title: "Target row" })]),
        revealLocationResource("local:target", { project_key: "p", tier: "current" }, { title: "Target row" }),
      ],
      revealTarget: "local:target",
      expectedSection: "Projects",
      expectedRow: "Target row",
    },
    {
      name: "a reveal opens a pinned section it lands in",
      expansion: { "pinsection:pins": false },
      resources: [
        resource(
          { kind: "pin_catalog", offset: 0, limit: 100 },
          { generation_id: "g1", revision: 1, pin_sections: [{ id: "pins", name: "Pins", count: 1 }], remaining: 0 },
        ),
        resource(
          { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 },
          {
            generation_id: "g1",
            revision: 1,
            sessions: [summary({ ref: "pin-ref", title: "Pinned row" })],
            remaining: 0,
          },
        ),
        revealLocationResource("pin-ref", { pin_section_id: "pins" }),
      ],
      revealTarget: "pin-ref",
      expectedSection: "Pins",
      expectedRow: "Pinned row",
    },
  ];
  test.each(revealVisibleCases.map(({ name, ...fields }) => [name, fields] as const))(
    "%s",
    async (_name, { expansion, resources, revealTarget, expectedSection, expectedRow }) => {
      const restoreScroll = stubScrollIntoView();
      localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify(expansion));
      installState(resources);
      const consumed = vi.fn();
      try {
        render(<Rail revealTarget={revealTarget} onRevealConsumed={consumed} />);
        await act(async () => undefined);
        expect(sectionDisclosure(expectedSection).getAttribute("aria-expanded")).toBe("true");
        expect(within(sectionRoot(expectedSection)).getByText(expectedRow)).toBeTruthy();
        expect(consumed).toHaveBeenCalledTimes(1);
      } finally {
        restoreScroll();
      }
    },
  );

  // The fold a project is revealed in and the catalog that carries it must
  // come from one decision: a legacy test_runs summary renders in Projects,
  // while its page still comes from the test_runs catalog. The catalog and
  // the project root are left unloaded so the reveal reaches the request path
  // instead of finding the row already rendered.
  const revealCatalogCases = [
    {
      name: "a reveal of a legacy test-run project opens Projects and loads its source catalog",
      expansion: { [PROJECTS_SECTION_KEY]: false },
      resources: [
        resource(
          { kind: "catalog", catalog: "test_runs", offset: 0, limit: 100 },
          {
            generation_id: "g1",
            revision: 1,
            projects: [{ key: "tr", name: "Test run", session_count: 1 }],
            remaining: 0,
          },
        ),
        revealLocationResource("local:target", { project_key: "tr", tier: "current" }, { title: "Target row" }),
      ],
      expectedExpandedKey: PROJECTS_SECTION_KEY,
      expectedDisclosure: "Projects",
      expectedCatalog: "test_runs",
      expectedProject: "tr",
    },
    {
      name: "a reveal of an archived project opens Archived sessions and loads its catalog",
      expansion: {},
      resources: [
        resource(
          { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
          {
            generation_id: "g1",
            revision: 1,
            projects: [{ key: "old", name: "Old project", session_count: 1 }],
            remaining: 0,
          },
        ),
        revealLocationResource("local:target", { project_key: "old" }),
      ],
      expectedExpandedKey: ARCHIVED_SECTION_KEY,
      expectedDisclosure: /Archived sessions/,
      expectedCatalog: "archived_projects",
      expectedProject: "old",
    },
  ];
  test.each(revealCatalogCases.map(({ name, ...fields }) => [name, fields] as const))("%s", async (_name, row) => {
    const { expansion, resources, expectedExpandedKey, expectedDisclosure, expectedCatalog, expectedProject } = row;
    const loadCatalog = vi.fn().mockResolvedValue(undefined);
    const loadProject = vi.fn().mockResolvedValue(undefined);
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify(expansion));
    installState(resources);
    navigationStore.setState({ loadCatalog, loadProject });
    render(<Rail revealTarget="local:target" />);
    await act(async () => undefined);
    expect(navigationStore.getState().expanded.get(expectedExpandedKey)).toBe(true);
    expect(sectionDisclosure(expectedDisclosure).getAttribute("aria-expanded")).toBe("true");
    expect(loadCatalog).toHaveBeenCalledWith(expectedCatalog);
    expect(loadProject).toHaveBeenCalledWith(expectedProject);
  });

  test("archived project rows fold by local date and each fold toggles its own rows", () => {
    const now = new Date();
    const today = new Date(now.getFullYear(), now.getMonth(), now.getDate(), 9).toISOString();
    const older = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 200, 9).toISOString();
    localStorage.setItem(
      EXPANSION_STORAGE_KEY,
      JSON.stringify({ [ARCHIVED_SECTION_KEY]: true, "projectnode:old": true }),
    );
    installState([
      resource(
        { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "old", name: "Old project", session_count: 2 }],
          remaining: 0,
        },
      ),
      projectResource("old", [
        summary({ ref: "local:today", session_id: "today", title: "Today row", updated_at: today }),
        summary({ ref: "local:older", session_id: "older", title: "Old row", updated_at: older }),
      ]),
    ]);
    render(<Rail />);
    const folds = () => screen.getAllByTestId("rail-row-archive-date");
    expect(folds().map((fold) => fold.dataset.archiveDate)).toEqual(["today", "older"]);
    expect(document.querySelector('[data-session-ref="local:today"]')).toBeTruthy();
    expect(document.querySelector('[data-session-ref="local:older"]')).toBeTruthy();

    fireEvent.keyDown(folds()[0]?.closest('[role="treeitem"]') as HTMLElement, { key: "Enter" });
    expect(document.querySelector('[data-session-ref="local:today"]')).toBeNull();
    expect(document.querySelector('[data-session-ref="local:older"]')).toBeTruthy();
    fireEvent.keyDown(folds()[0]?.closest('[role="treeitem"]') as HTMLElement, { key: "Enter" });
    expect(document.querySelector('[data-session-ref="local:today"]')).toBeTruthy();
  });

  test("archived date folds move to Yesterday when the rail clock crosses midnight", () => {
    vi.useFakeTimers();
    try {
      const start = new Date(2026, 11, 15, 23, 59, 30).getTime();
      vi.setSystemTime(start);
      const today = new Date(2026, 11, 15, 9).toISOString();
      localStorage.setItem(
        EXPANSION_STORAGE_KEY,
        JSON.stringify({ [ARCHIVED_SECTION_KEY]: true, "projectnode:old": true }),
      );
      installState([
        resource(
          { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
          {
            generation_id: "g1",
            revision: 1,
            projects: [{ key: "old", name: "Old project", session_count: 1 }],
            remaining: 0,
          },
        ),
        projectResource("old", [
          summary({ ref: "local:today", session_id: "today", title: "Today row", updated_at: today }),
        ]),
      ]);
      render(<Rail />);
      const foldBucket = () => screen.getAllByTestId("rail-row-archive-date")[0]?.dataset.archiveDate;
      expect(foldBucket()).toBe("today");
      act(() => {
        vi.advanceTimersByTime(60_000);
      });
      expect(foldBucket()).toBe("yesterday");
    } finally {
      vi.useRealTimers();
    }
  });

  test("a reveal opens a collapsed archived date fold on the way to its row", async () => {
    const restoreScroll = stubScrollIntoView();
    const now = new Date();
    const today = new Date(now.getFullYear(), now.getMonth(), now.getDate(), 9).toISOString();
    const foldId = railNodeExports.archiveDateFoldId("projectnode:old", "today");
    localStorage.setItem(
      EXPANSION_STORAGE_KEY,
      JSON.stringify({ [ARCHIVED_SECTION_KEY]: true, "projectnode:old": true, [foldId]: false }),
    );
    installState([
      resource(
        { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "old", name: "Old project", session_count: 1 }],
          remaining: 0,
        },
      ),
      projectResource("old", [
        summary({ ref: "local:today", session_id: "today", title: "Today row", updated_at: today }),
      ]),
    ]);
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="local:today" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(navigationStore.getState().expanded.get(foldId)).toBe(true);
      expect(document.querySelector('[data-session-ref="local:today"]')).toBeTruthy();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      restoreScroll();
    }
  });

  // An older hub can return active and archived projects together in the
  // test_runs catalog. Each row belongs to the fold its own is_archived
  // names, and its source catalog still owns the page reads.
  test("a mixed legacy test_runs page splits across the project folds by archive status", () => {
    const legacy = () =>
      resource(
        { kind: "catalog", catalog: "test_runs", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [
            { key: "legacy-active", name: "Legacy active", session_count: 0 },
            { key: "legacy-archived", name: "Legacy archived", session_count: 0, is_archived: true },
          ],
          remaining: 0,
        },
      );
    localStorage.setItem(
      EXPANSION_STORAGE_KEY,
      JSON.stringify({ [PROJECTS_SECTION_KEY]: false, [ARCHIVED_SECTION_KEY]: true }),
    );
    installState([legacy()]);
    const first = render(<Rail />);
    // The Projects fold owns the active row while the Archived fold keeps the
    // archived one: no third fold hides either.
    expect(document.querySelector('[data-project-key="legacy-active"]')).toBeNull();
    expect(document.querySelector('[data-project-key="legacy-archived"]')).toBeTruthy();
    first.unmount();

    localStorage.setItem(
      EXPANSION_STORAGE_KEY,
      JSON.stringify({ [PROJECTS_SECTION_KEY]: true, [ARCHIVED_SECTION_KEY]: false }),
    );
    installState([legacy()]);
    render(<Rail />);
    expect(document.querySelector('[data-project-key="legacy-active"]')).toBeTruthy();
    expect(document.querySelector('[data-project-key="legacy-archived"]')).toBeNull();
  });

  test.each([
    ["test_runs", false],
    ["test_runs", true],
    ["archived_projects", false],
    ["archived_projects", true],
  ] as const)(
    "same-key folders in projects and %s expand and page independently, reveal: %s",
    async (catalog, reveal) => {
      if (reveal) onTestFinished(stubScrollIntoView());
      resetArchivedListStoreForTests();
      const client = new FakeClient("ready");
      const key = "no-project";
      const first = `local:${catalog}-0`;
      const second = `local:${catalog}-1`;
      const archived = catalog === "archived_projects";
      const target = archived ? second : first;
      const archivedReads: unknown[] = [];
      client.on("evener/archived/list", (params) => {
        archivedReads.push(params);
        if (params.catalog !== "archived_projects") return { sessions: [], total: 0 };
        return params.cursor === "cursor-1"
          ? { sessions: [summary({ ref: second, live: false })], total: 2 }
          : { sessions: [summary({ ref: first, live: false })], total: 2, nextCursor: "cursor-1" };
      });
      const manifest = emptyManifest();
      manifest.catalogs.projects.count = 1;
      manifest.catalogs[catalog].count = 1;
      client.on("evener/navigation/read", (params) => {
        const reply = (body: unknown) => wireSnapshot(params, body, '"one"', 1, "g1");
        if (params.resource === "manifest") return reply(manifest);
        if (params.resource === "catalog") {
          return reply({
            projects: [
              {
                key,
                name: params.catalog,
                is_archived: params.catalog === "archived_projects",
                more_archived: params.catalog === "archived_projects" ? 2 : 0,
                session_count: 2,
                default_expanded: false,
              },
            ],
          });
        }
        if (params.resource === "location") {
          const response = reply({ session: summary({ ref: params.ref, live: false }) });
          const snapshot = response.data as NavigationSnapshot;
          const metadata = {
            ...(snapshot.metadata as Record<string, unknown>),
            project_key: key,
            catalog,
            tier: archived ? "archived" : "current",
          };
          return { ...response, data: { ...snapshot, metadata } };
        }
        if (params.projectKey === key) {
          if (params.catalog === "archived_projects") return reply({});
          const source = params.catalog ?? "projects";
          const row = summary({ ref: `local:${source}-${params.offset ?? 0}`, live: false });
          if (params.resource === "project_page") return reply({ sessions: [row], remaining: 0 });
          const body = { current: { sessions: [row], remaining: 1 } };
          const response = reply(body);
          const snapshot = response.data as NavigationSnapshot;
          return { ...response, data: { ...snapshot, metadata: projectRemaining(snapshot.metadata, body) } };
        }
        throw new Error(`unexpected navigation request ${JSON.stringify(params)}`);
      });
      connectionStore.setState({ state: "ready", serverInfo: undefined, client });
      navigationStore.init(client, { version: 1, generationId: "g1", sequence: 1, readVersions: [3] });
      await Promise.all([
        navigationStore.getState().loadCatalog("projects"),
        navigationStore.getState().loadCatalog(catalog),
      ]);
      const consumed = vi.fn();
      render(<Rail revealTarget={reveal ? target : undefined} onRevealConsumed={consumed} />, client);
      if (!reveal && archived) act(() => navigationStore.getState().setRowExpanded(ARCHIVED_SECTION_KEY, true));
      const folders = () => document.querySelectorAll<HTMLElement>('[data-project-key] [data-testid="rail-chevron"]');
      const refs = () =>
        Array.from(document.querySelectorAll<HTMLElement>("[data-session-ref]"), (row) => row.dataset.sessionRef);
      await waitFor(() => expect(folders()).toHaveLength(2));
      if (reveal) {
        await waitFor(() => expect(consumed).toHaveBeenCalledTimes(1));
      } else {
        fireEvent.click(folders()[1]!);
        await waitFor(() => expect(refs()).toEqual([first]));
        fireEvent.click(screen.getByTestId("rail-row-overflow"));
      }
      await waitFor(() => expect(refs()).toEqual(reveal && !archived ? [first] : [first, second]));
      if (archived) {
        expect(archivedReads).toEqual([
          { catalog, projectKey: key },
          { catalog, projectKey: key, cursor: "cursor-1" },
        ]);
      }
      if (reveal) return;
      fireEvent.click(folders()[0]!);
      await waitFor(() => expect(refs()).toEqual(["local:projects-0", first, second]));
      fireEvent.click(folders()[1]!);
      expect(refs()).toEqual(["local:projects-0"]);
    },
  );

  // A location names the catalog that holds its project, so a deep link can
  // open the right fold before any catalog page has arrived.
  test("a location's source catalog places a reveal before its project is listed", async () => {
    const loadCatalog = vi.fn().mockResolvedValue(undefined);
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([
      resource(
        { kind: "location", ref: "local:target" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:target",
          top_level_ref: "local:target",
          top_level: true,
          catalog: "archived_projects",
          project_key: "old",
          tier: "current",
          session: summary({ ref: "local:target" }),
        },
      ),
    ]);
    navigationStore.setState({ loadCatalog, loadProject });
    render(<Rail revealTarget="local:target" />);
    await act(async () => undefined);
    const expanded = navigationStore.getState().expanded;
    expect(expanded.get(ARCHIVED_SECTION_KEY)).toBe(true);
    expect(expanded.get(PROJECTS_SECTION_KEY)).toBeUndefined();
    expect(loadCatalog).toHaveBeenCalledWith("archived_projects");
    expect(loadProject).toHaveBeenCalledWith("old");
  });

  test.each([false, true])("Projects continues a legacy page ending in an archived project: %s", (archived) => {
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ [PROJECTS_SECTION_KEY]: false }));
    installState([
      resource(
        { kind: "catalog", catalog: "test_runs", offset: 5, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "legacy", name: "Legacy", session_count: 0, is_archived: archived }],
          remaining: 2,
        },
      ),
    ]);
    const loadCatalog = vi.fn().mockResolvedValue(undefined);
    navigationStore.setState({ loadCatalog });
    render(<Rail />);
    // Later rows can be active even if everything loaded so far is archived.
    expect(screen.queryByTestId("rail-row-overflow")).toBeNull();
    act(() => {
      navigationStore.getState().setRowExpanded(PROJECTS_SECTION_KEY, true);
    });
    fireEvent.click(screen.getByTestId("rail-row-overflow"));
    expect(loadCatalog).toHaveBeenCalledWith("test_runs", 6, 100);
  });

  test("leads the top row with the wordmark, then Settings, Search and Hide in order, and preserves navigation", () => {
    installState();
    const onHide = vi.fn();
    render(<Rail onHide={onHide} />);
    const brand = within(screen.getByTestId("rail-brand"));
    const wordmark = brand.getByTestId("rail-wordmark");
    const settings = brand.getByRole("button", { name: "Settings" });
    const search = brand.getByRole("button", { name: "Search" });
    const hide = brand.getByRole("button", { name: "Hide sidebar" });
    for (const [left, right] of [
      [wordmark, settings],
      [settings, search],
      [search, hide],
    ] as const) {
      expect(left.compareDocumentPosition(right) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    }
    // The wordmark and the three actions are the row's whole content: the
    // connected hub's own name is not a second identity line beside them.
    expect(brand.getAllByRole("button")).toHaveLength(3);
    expect(screen.getAllByRole("button", { name: "Settings" })).toHaveLength(1);
    const previousPath = window.location.pathname;
    try {
      window.history.replaceState({}, "", "/new");
      fireEvent.click(settings);
      expect(window.location.pathname).toBe("/settings");
      fireEvent.click(hide);
      expect(onHide).toHaveBeenCalledOnce();
    } finally {
      window.history.replaceState({}, "", previousPath);
    }
  });

  test("the header names the product without rendering a needs-you summary pill", () => {
    installState([], manifest({ attentionSummary: { needsYou: 2, error: 0, working: 0 } }));
    render(<Rail />);
    expect(screen.getByText("evener")).toBeTruthy();
    expect(screen.queryByTestId("rail-needs-you")).toBeNull();
  });

  test("the mark leads the wordmark as decoration", () => {
    installState();
    render(<Rail />);
    const brand = within(screen.getByTestId("rail-brand"));
    const mark = brand.getByTestId("rail-mark");
    expect(mark.getAttribute("aria-hidden")).toBe("true");
    expect(
      mark.compareDocumentPosition(brand.getByTestId("rail-wordmark")) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  // The header's three icons are drawn, not typed: global.css subsets the sans
  // face to Latin, so the text glyphs these buttons carried (the gear, the magnifier,
  // the burger) came from whatever system fallback happened to have those code
  // points, at whatever weight it drew them - right beside the app's own SVG
  // chevrons and open-box icon.
  test("the header icon buttons draw SVG icons, not text glyphs outside the subsetted font", () => {
    installState();

    render(<Rail onHide={vi.fn()} />);

    const brand = within(screen.getByTestId("rail-brand"));
    for (const label of ["Settings", "Search", "Hide sidebar"]) {
      const button = brand.getByRole("button", { name: label });
      expect(button.querySelector("svg")).toBeTruthy();
      expect(button.textContent?.trim()).toBe("");
    }
  });

  test("the header's three icon buttons all rest without a tooltip", () => {
    installState();
    render(<Rail onHide={vi.fn()} />);
    const brand = within(screen.getByTestId("rail-brand"));
    const buttons = ["Settings", "Search", "Hide sidebar"].map((label) => brand.getByRole("button", { name: label }));
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      for (const button of buttons) {
        fireEvent.mouseEnter(button);
        act(() => {
          vi.advanceTimersByTime(SHOW_DELAY_MS);
        });
        expect(screen.queryByRole("tooltip")).toBeNull();
        fireEvent.mouseLeave(button);
      }
    } finally {
      vi.useRealTimers();
    }
  });

  test("renders loaded global and project resources without a transport read", () => {
    installState([
      sectionResource("live", [summary({ title: "Live resource" })]),
      catalogResource([{ key: "p", name: "Proj", session_count: 1 }]),
      projectResource("p", [summary({ title: "Project resource" })]),
    ]);
    render(<Rail />);
    expect(screen.getByText("Live resource")).toBeTruthy();
    expect(screen.getAllByText("Proj").length).toBeGreaterThan(0);
    const { loadManifest, loadSection, loadCatalog, loadProject } = navigationStore.getState();
    for (const load of [loadManifest, loadSection, loadCatalog, loadProject]) expect(load).not.toHaveBeenCalled();
  });

  test("the hosted New-session action hands off its visible screen position and yields to an overlying layer", async () => {
    const before = window.location.pathname;
    const hitTest = Object.getOwnPropertyDescriptor(document, "elementFromPoint");
    const ua = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerWorkspaceControls/1");
    const rect = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockReturnValue(new DOMRect(10, 320, 44, 44));
    let covered = false;
    Object.defineProperty(document, "elementFromPoint", {
      configurable: true,
      value: () => (covered ? document.body : document.querySelector('[data-testid="rail-new-session"]')),
    });
    const messages: { id: string; frame: unknown }[] = [];
    vi.stubGlobal("ReactNativeWebView", { postMessage: (message: string) => messages.push(JSON.parse(message)) });
    vi.stubGlobal("ResizeObserver", StubResizeObserver);
    vi.stubGlobal("IntersectionObserver", StubResizeObserver);
    const viewport = Object.assign(new EventTarget(), { scale: 1 });
    vi.stubGlobal("visualViewport", viewport);
    const command = (type: string, id: string) =>
      act(() => {
        window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify({ type, id }) }));
      });
    try {
      const container = document.body.appendChild(document.createElement("section"));
      container.setAttribute("role", "dialog");
      let entering = true;
      Object.defineProperty(container, "getAnimations", { value: () => (entering ? [{ playState: "running" }] : []) });
      renderUI(
        <ClientProvider client={new FakeClient()}>
          <Rail />
        </ClientProvider>,
        { container },
      );
      const button = screen.getByTestId("rail-new-session");
      expect(messages.at(-1)?.frame).toBeNull();
      expect(button.hasAttribute("aria-hidden")).toBe(false);
      entering = false;
      fireEvent.animationEnd(container);
      const published = messages.find(({ frame }) => frame);
      if (!published) throw new Error("Missing native create button");
      expect(published.frame).toEqual({ x: 10, y: 320, width: 44, height: 44 });
      expect(button.hasAttribute("aria-hidden")).toBe(false);
      covered = true;
      command("createButtonShown", published.id);
      expect(messages.at(-1)?.frame).toBeNull();
      expect(button.hasAttribute("aria-hidden")).toBe(false);
      covered = false;
      fireEvent.scroll(window);
      expect(messages.at(-1)?.frame).toEqual(published.frame);
      command("createButtonShown", published.id);
      expect(button.getAttribute("aria-hidden")).toBe("true");
      viewport.scale = 2;
      act(() => viewport.dispatchEvent(new Event("resize")));
      expect(messages.at(-1)?.frame).toBeNull();
      expect(button.hasAttribute("aria-hidden")).toBe(false);
      viewport.scale = 1;
      act(() => viewport.dispatchEvent(new Event("resize")));
      await act(async () => {
        container.dataset.motion = "opening";
      });
      expect(messages.at(-1)?.frame).toBeNull();
      rect.mockReturnValue(new DOMRect(224, 320, 44, 44));
      await act(async () => {
        delete container.dataset.motion;
      });
      expect(messages.at(-1)?.frame).toEqual({ x: 224, y: 320, width: 44, height: 44 });
      command("createSession", "different-rail");
      expect(window.location.pathname).toBe(before);
      covered = true;
      fireEvent.scroll(window);
      expect(messages.at(-1)?.frame).toBeNull();
      command("createSession", published.id);
      expect(window.location.pathname).toBe(before);
      covered = false;
      fireEvent.scroll(window);
      command("createSession", published.id);
      expect(window.location.pathname).toBe("/new");
    } finally {
      cleanup();
      if (hitTest) Object.defineProperty(document, "elementFromPoint", hitTest);
      else Reflect.deleteProperty(document, "elementFromPoint");
      rect.mockRestore();
      ua.mockRestore();
      vi.unstubAllGlobals();
      window.history.replaceState({}, "", before);
    }
  });

  test("can delegate scrolling to its parent container", () => {
    installState([sectionResource("live", [summary({ title: "Live resource" })])]);
    const { container } = render(<Rail scrollOwner="parent" />);
    const body = container.querySelector(`.${railStyles.body}`);

    expect(body).toBeTruthy();
    expect(railStyles.parentScrollBody).toBeTruthy();
    expect(body?.className.split(/\s+/)).toContain(railStyles.parentScrollBody);
  });

  test("renders New session as a sticky floating action inside .body in both rail-scroll and parent-scroll modes, dismissing mobile chrome on click", () => {
    installState([sectionResource("live", [summary({ title: "Live resource" })])]);
    const { container, unmount } = render(<Rail scrollOwner="rail" />);

    const button = screen.getByRole("button", { name: "New session" });
    expect(button.getAttribute("data-testid")).toBe("rail-new-session");
    const body = container.querySelector(`.${railStyles.body}`);
    const row = container.querySelector(`.${railStyles.newSessionRow}`);
    expect(body).not.toBeNull();
    expect(row).not.toBeNull();
    expect(body?.contains(button)).toBe(true);
    expect(row?.contains(button)).toBe(true);
    expect(body?.lastElementChild).toBe(row);
    expect(container.querySelector(`.${railStyles.header}`)?.contains(button)).toBe(false);
    expect(button.classList.contains(buttonStyles.primary ?? "")).toBe(true);
    expect(button.classList.contains(buttonStyles.secondary ?? "")).toBe(false);
    expect(button.querySelector("svg")).toBeTruthy();
    expect(button.textContent).toBe("");

    try {
      fireEvent.click(button);
      expect(`${window.location.pathname}${window.location.search}`).toBe("/new");
    } finally {
      window.history.replaceState({}, "", "/");
    }
    unmount();

    // Mobile drawer (scrollOwner="parent") floats the same sticky FAB inside
    // .body so it overlays the session list without an external Sheet footer,
    // and dismisses the drawer before navigating to /new.
    const onDismiss = vi.fn();
    const drawerRender = render(
      <NavigationChromeProvider value={onDismiss}>
        <Rail scrollOwner="parent" />
      </NavigationChromeProvider>,
    );
    const drawerButton = screen.getByTestId("rail-new-session");
    const drawerBody = drawerRender.container.querySelector(`.${railStyles.body}`);
    expect(drawerBody?.contains(drawerButton)).toBe(true);
    try {
      fireEvent.click(drawerButton);
      expect(onDismiss).toHaveBeenCalledOnce();
      expect(`${window.location.pathname}${window.location.search}`).toBe("/new");
    } finally {
      window.history.replaceState({}, "", "/");
    }
    drawerRender.unmount();

    // Edge-gutter hosts suppress the in-list FAB via RailCreateActionProvider.
    render(
      <RailCreateActionProvider value={true}>
        <Rail scrollOwner="parent" />
      </RailCreateActionProvider>,
    );
    expect(screen.queryByTestId("rail-new-session")).toBeNull();
  });

  test.each(["v3"] as const)("shows a visible skeleton for a pending %s manifest until it settles", (mode) => {
    const empty = emptyManifest();
    const pendingManifest = {
      ...resource({ kind: "manifest" }, empty),
      data: null,
      loading: true,
    } as ResourceState<NavigationManifest>;
    installState([], empty);
    navigationStore.setState({ mode, manifest: pendingManifest });

    render(<Rail />);

    expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
    expect(screen.queryByText(/no sessions yet/i)).toBeNull();
    act(() => navigationStore.setState({ manifest: resource({ kind: "manifest" }, empty) }));
    expect(screen.queryByRole("status", { name: "Loading" })).toBeNull();
    expect(screen.getByText(/no sessions yet/i)).toBeTruthy();
    expect(screen.getByText("No sessions yet")).toBeTruthy();
    expect(screen.queryByText(/command line/i)).toBeNull();
  });
  test("shows a visible skeleton for a pending v2 resource until it settles", () => {
    const empty = emptyManifest();
    const pendingSection = {
      ...sectionResource("live", []),
      data: null,
      loading: true,
    } as ResourceState;
    installState([pendingSection], empty);
    navigationStore.setState({ mode: "v3" });

    render(<Rail />);

    expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
    expect(screen.queryByText(/no sessions yet/i)).toBeNull();
    const settledSection = sectionResource("live", []);
    act(() => navigationStore.setState({ resources: new Map([[keyID(settledSection.key), settledSection]]) }));
    expect(screen.queryByRole("status", { name: "Loading" })).toBeNull();
    expect(screen.getByText(/no sessions yet/i)).toBeTruthy();
  });
  test("does not treat stale resources as pending and keeps last-good rows visible", () => {
    const empty = emptyManifest();
    const staleEmpty = { ...sectionResource("live", []), stale: true };
    installState([staleEmpty], empty);
    navigationStore.setState({ mode: "v3" });

    render(<Rail />);

    expect(screen.queryByRole("status", { name: "Loading" })).toBeNull();
    expect(screen.getByText(/no sessions yet/i)).toBeTruthy();

    const staleLastGood = {
      ...sectionResource("live", [summary({ title: "Last good session" })]),
      stale: true,
    };
    act(() => navigationStore.setState({ resources: new Map([[keyID(staleLastGood.key), staleLastGood]]) }));
    expect(screen.queryByRole("status", { name: "Loading" })).toBeNull();
    expect(screen.getByText("Last good session")).toBeTruthy();
    expect(screen.queryByText(/no sessions yet/i)).toBeNull();
  });
  test("transitions from unknown loading to a terminal navigation error", () => {
    const empty = emptyManifest();
    installState([], empty);
    navigationStore.setState({ mode: "unknown" });

    render(<Rail />);

    expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
    expect(screen.queryByText(/no sessions yet/i)).toBeNull();
    act(() => navigationStore.setState({ mode: "error" }));
    expect(screen.queryByRole("status", { name: "Loading" })).toBeNull();
    expect(screen.getByText(/couldn't load sessions/i)).toBeTruthy();
  });
  test("expanding a summary loads one canonical project root", async () => {
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([catalogResource([{ key: "p", name: "Proj", session_count: 1 }])]);
    navigationStore.setState({ loadProject });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledTimes(1);
    expect(loadProject).toHaveBeenCalledWith("p");
  });
  test.each(["projects", "archived_projects", "test_runs"] as const)(
    "hydrates a default-expanded project discovered on a later v2 %s catalog page exactly once",
    async (catalog) => {
      const projectKey = `${catalog}-late`;
      const catalogKey = { kind: "catalog", catalog, offset: 1, limit: 100 } as const;
      const projectSummary = {
        key: projectKey,
        name: `Late ${catalog}`,
        session_count: 1,
        default_expanded: true,
      };
      const summaryKey = scopedEntityKey(catalogKey, "1");
      const catalogPage = normalizedResource(
        catalogKey,
        { projects: [projectSummary], remaining: 0 },
        {
          metadata: { remaining: 0 },
          entities: [{ key: summaryKey, kind: "project", value: projectSummary }],
          containers: [
            {
              key: navigationRootContainerKey(catalogKey, "projects"),
              owner: { kind: "resource_root", slot: "projects" },
              children: [summaryKey],
            },
          ],
        },
      );
      const loaded = graphProjectResource(
        projectKey,
        "2",
        "3",
        summary({ ref: `local:${projectKey}`, session_id: projectKey, title: `Loaded ${catalog}` }),
      );
      const loadProject = vi.fn(async (_projectKey: string): Promise<ResourceState<NavigationProjectResource>> => {
        navigationStore.setState((state) => ({
          resources: new Map([...state.resources, [keyID(loaded.key), loaded as ResourceState]]),
        }));
        return loaded;
      });
      installState([catalogPage as ResourceState]);
      navigationStore.setState({ mode: "v3", loadProject });

      render(<Rail />);
      await act(async () => undefined);

      expect(loadProject).toHaveBeenCalledTimes(1);
      expect(loadProject).toHaveBeenCalledWith(projectKey);
      const model = adaptNavigationResources(navigationStore.getState());
      // The legacy catalog's projects render under the archive-status lists.
      const collection = catalog === "archived_projects" ? model.archivedProjects : model.projects;
      expect(collection.find((project) => project.key === projectKey)).toMatchObject({
        loaded: true,
        sessions: [{ title: `Loaded ${catalog}` }],
      });
    },
  );
  test("a settled gone v2 project stays unloaded and is not rehydrated", async () => {
    const catalog = catalogResource([{ key: "gone", name: "Gone", session_count: 1, default_expanded: true }]);
    const stale = graphProjectResource("gone", "4", "5", summary({ ref: "local:gone", title: "Deleted" }));
    const gone = {
      ...stale,
      normalized: { ...stale.normalized!, presence: "gone" as const },
    };
    const loadProject = vi.fn().mockResolvedValue(undefined);
    installState([catalog, gone]);
    navigationStore.setState({ mode: "v3", loadProject });

    render(<Rail />);
    await act(async () => undefined);

    expect(
      adaptNavigationResources(navigationStore.getState()).projects.find((project) => project.key === "gone"),
    ).toMatchObject({
      loaded: false,
      sessions: [],
    });
    expect(loadProject).not.toHaveBeenCalled();
    expect(screen.queryByText("Deleted")).toBeNull();
  });

  test("renders a loaded root's bounded overflow as a canonical page descriptor", () => {
    const loadProjectPage = vi.fn();
    const row = summary({ ref: "local:current", title: "Current", state: "active" });
    installState([catalogResource([{ key: "p", name: "Proj", session_count: 3 }]), projectResource("p", [row], 2)]);
    navigationStore.setState({ loadProjectPage });
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    fireEvent.click(screen.getByText("+2 older"));
    expect(loadProjectPage).toHaveBeenCalledTimes(1);
    expect(loadProjectPage).toHaveBeenCalledWith("p", "current", 1, 2);
  });
  test("loads one global overflow page and deduplicates repeated activation", async () => {
    // The real loadSection resolves the page resource whether or not the read
    // worked, with a failure recorded in `error`. A mock resolving nothing is
    // a shape the rail never sees, and reading `error` off it throws.
    const page = resource(
      { kind: "section", section: "live", offset: 1, limit: 50 },
      { generation_id: "g1", revision: 1, sessions: [], remaining: 0, truncated: false },
    );
    const loadSection = vi.fn().mockResolvedValue(page);
    installState([sectionResource("live", [summary({ title: "Live" })], 3)]);
    navigationStore.setState({ loadSection });
    render(<Rail />);
    const older = screen.getByText("+3 older");
    fireEvent.click(older);
    fireEvent.click(older);
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledTimes(1);
    expect(loadSection).toHaveBeenCalledWith("live", 1, 50);
    // A page carrying no error is a successful read: it reaches no toast.
    expect(toastKinds()).not.toContain("error");
  });
  test("advances every bounded view by returned top-level rows", () => {
    const globalRows = [summary({ ref: "global:a" }), summary({ ref: "global:b" })];
    const pinRows = [summary({ ref: "pin:a" }), summary({ ref: "pin:b" })];
    const rootRows = [summary({ ref: "root:a" }), summary({ ref: "root:b" })];
    const pageRows = [summary({ ref: "page:a" }), summary({ ref: "page:b" })];
    installState([
      resource(
        { kind: "section", section: "live", offset: 2, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: globalRows, remaining: 3, truncated: true },
      ),
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          pin_sections: [{ id: "pins", name: "Pins", count: 5 }],
          remaining: 0,
        },
      ),
      resource(
        { kind: "pin_section", sectionId: "pins", offset: 3, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: pinRows, remaining: 2, truncated: true },
      ),
      resource(
        { kind: "catalog", catalog: "projects", offset: 4, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [
            { key: "p", name: "Project", session_count: 6 },
            { key: "q", name: "Root only", session_count: 6 },
          ],
          remaining: 2,
        },
      ),
      projectResource("p", rootRows, 4),
      projectResource("q", rootRows, 4),
      resource(
        { kind: "project_page", projectKey: "p", tier: "current", offset: 2, limit: 50 },
        {
          generation_id: "g1",
          revision: 1,
          key: "p",
          tier: "current",
          offset: 2,
          sessions: pageRows,
          remaining: 2,
          truncated: true,
        },
      ),
    ]);

    const adapted = adaptNavigationResources(navigationStore.getState());
    expect(adapted.liveOverflow?.offset).toBe(4);
    expect(adapted.pinSections[0]?.offset).toBe(5);
    expect(adapted.catalogOverflow?.projects?.offset).toBe(6);
    expect(adapted.projects.find((project) => project.key === "p")?.nextOffsets).toMatchObject({ current: 4 });
    expect(adapted.projects.find((project) => project.key === "q")?.nextOffsets).toMatchObject({ current: 2 });
  });
  test("project model cache includes ordered project-page dependencies", () => {
    const catalogKey = { kind: "catalog", catalog: "projects", offset: 0, limit: 100 } as const;
    const projectKey = { kind: "project", projectKey: "p" } as const;
    const siblingProjectKey = { kind: "project", projectKey: "q" } as const;
    const projectSummary = { key: "p", name: "Project", session_count: 2 };
    const siblingSummary = { key: "q", name: "Sibling", session_count: 1 };
    const projectSummaryKey = scopedEntityKey(catalogKey, "1");
    const siblingSummaryKey = scopedEntityKey(catalogKey, "2");
    const catalog = normalizedResource(
      catalogKey,
      { projects: [projectSummary, siblingSummary] },
      {
        metadata: {},
        entities: [
          { key: projectSummaryKey, kind: "project", value: projectSummary },
          { key: siblingSummaryKey, kind: "project", value: siblingSummary },
        ],
        containers: [
          {
            key: navigationRootContainerKey(catalogKey, "projects"),
            owner: { kind: "resource_root", slot: "projects" },
            children: [projectSummaryKey, siblingSummaryKey],
          },
        ],
      },
    );
    const projectEntityKey = scopedEntityKey(projectKey, "3");
    const rootSessionKey = scopedEntityKey(projectKey, "4");
    const root = normalizedResource(
      projectKey,
      { current_remaining: 1, recent_remaining: 0, archived_remaining: 0 },
      {
        metadata: { current_remaining: 1, recent_remaining: 0, archived_remaining: 0 },
        entities: [
          { key: projectEntityKey, kind: "project", value: { key: "p" } },
          sessionEntity(rootSessionKey, summary({ ref: "root", session_id: "root", title: "Root" })),
        ],
        containers: [
          {
            key: navigationOwnedContainerKey(projectEntityKey, "current"),
            owner: { kind: "entity", entityKey: projectEntityKey, slot: "current" },
            children: [rootSessionKey],
          },
          {
            key: navigationOwnedContainerKey(projectEntityKey, "recent"),
            owner: { kind: "entity", entityKey: projectEntityKey, slot: "recent" },
            children: [],
          },
          {
            key: navigationOwnedContainerKey(projectEntityKey, "archived"),
            owner: { kind: "entity", entityKey: projectEntityKey, slot: "archived" },
            children: [],
          },
          childContainer(rootSessionKey),
        ],
      },
    );
    const siblingEntityKey = scopedEntityKey(siblingProjectKey, "5");
    const siblingSessionKey = scopedEntityKey(siblingProjectKey, "6");
    const siblingRoot = normalizedResource(
      siblingProjectKey,
      { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
      {
        metadata: { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
        entities: [
          { key: siblingEntityKey, kind: "project", value: { key: "q" } },
          sessionEntity(siblingSessionKey, summary({ ref: "sibling", session_id: "sibling", title: "Sibling row" })),
        ],
        containers: [
          ...(["current", "recent", "archived"] as const).map((tier) => ({
            key: navigationOwnedContainerKey(siblingEntityKey, tier),
            owner: { kind: "entity" as const, entityKey: siblingEntityKey, slot: tier },
            children: tier === "current" ? [siblingSessionKey] : [],
          })),
          childContainer(siblingSessionKey),
        ],
      },
    );
    const page = (offset: number, digit: string, title: string) => {
      const key = { kind: "project_page", projectKey: "p", tier: "current", offset, limit: 50 } as const;
      const entityKey = scopedEntityKey(key, digit);
      const snapshot: NavigationSnapshot = {
        metadata: { remaining: 0 },
        entities: [sessionEntity(entityKey, summary({ ref: `page-${offset}`, session_id: `page-${offset}`, title }))],
        containers: [
          {
            key: navigationRootContainerKey(key, "sessions"),
            owner: { kind: "resource_root", slot: "sessions" },
            children: [entityKey],
          },
          childContainer(entityKey),
        ],
      };
      return normalizedResource(key, { remaining: 0 }, snapshot);
    };
    const pageOne = page(1, "7", "Page one");
    const baseResources = new Map([
      [keyID(catalog.key), catalog as ResourceState],
      [keyID(root.key), root as ResourceState],
      [keyID(siblingRoot.key), siblingRoot as ResourceState],
    ]);
    const state = { ...navigationStore.getState(), resources: baseResources };
    const initial = adaptNavigationResources(state);
    const repeated = adaptNavigationResources(state);
    expect(repeated.projects[0]).toBe(initial.projects[0]);
    expect(repeated.projects[1]).toBe(initial.projects[1]);

    const withPageState = {
      ...state,
      resources: new Map([...baseResources, [keyID(pageOne.key), pageOne as ResourceState]]),
    };
    const withPage = adaptNavigationResources(withPageState);
    expect(withPage.projects[0]).not.toBe(initial.projects[0]);
    expect(withPage.projects[0]?.sessions.map((row) => row.title)).toEqual(["Root", "Page one"]);

    const stableLookup = (_id: string, defaultExpanded: boolean) => defaultExpanded;
    const beforeNodes = projectNodes(withPage.projects, stableLookup);
    const unrelated = sectionResource("needs_you", [summary({ ref: "unrelated", title: "Unrelated" })]);
    const loadingAndErrorOnly = adaptNavigationResources({
      ...withPageState,
      resources: new Map([
        [keyID(catalog.key), catalog as ResourceState],
        [keyID(root.key), { ...root, loading: true, error: new Error("transient") } as ResourceState],
        [keyID(siblingRoot.key), siblingRoot as ResourceState],
        [keyID(pageOne.key), { ...pageOne, loading: true, error: new Error("transient") } as ResourceState],
        [keyID(unrelated.key), unrelated as ResourceState],
      ]),
    });
    const afterNodes = projectNodes(loadingAndErrorOnly.projects, stableLookup);
    expect(loadingAndErrorOnly.projects[0]).toBe(withPage.projects[0]);
    expect(loadingAndErrorOnly.projects[1]).toBe(withPage.projects[1]);
    expect(afterNodes[0]).toBe(beforeNodes[0]);
    expect(afterNodes[0]?.children).toBe(beforeNodes[0]?.children);
    expect(afterNodes[0]?.children[0]).toBe(beforeNodes[0]?.children[0]);
    expect(afterNodes[1]).toBe(beforeNodes[1]);
    expect(afterNodes[1]?.children).toBe(beforeNodes[1]?.children);

    const graphIdentityChanged = page(1, "7", "Page one");
    const changedGraph = adaptNavigationResources({
      ...state,
      resources: new Map([...baseResources, [keyID(graphIdentityChanged.key), graphIdentityChanged as ResourceState]]),
    });
    expect(changedGraph.projects[0]).not.toBe(withPage.projects[0]);

    const pageTwo = page(2, "8", "Page two");
    const twoPages = adaptNavigationResources({
      ...state,
      resources: new Map([
        ...baseResources,
        [keyID(pageTwo.key), pageTwo as ResourceState],
        [keyID(pageOne.key), pageOne as ResourceState],
      ]),
    });
    expect(twoPages.projects[0]).not.toBe(withPage.projects[0]);
    expect(twoPages.projects[0]?.sessions.map((row) => row.title)).toEqual(["Root", "Page one", "Page two"]);
    const removedPage = adaptNavigationResources({
      ...state,
      resources: new Map([...baseResources, [keyID(pageTwo.key), pageTwo as ResourceState]]),
    });
    expect(removedPage.projects[0]).not.toBe(twoPages.projects[0]);
  });
  test("joins a project's current and recent rows newest-created first", () => {
    const catalogKey = { kind: "catalog", catalog: "projects", offset: 0, limit: 100 } as const;
    const projectKey = { kind: "project", projectKey: "p" } as const;
    const projectSummary = { key: "p", name: "Project", session_count: 2 };
    const projectSummaryKey = scopedEntityKey(catalogKey, "1");
    const catalog = normalizedResource(
      catalogKey,
      { projects: [projectSummary] },
      {
        metadata: {},
        entities: [{ key: projectSummaryKey, kind: "project", value: projectSummary }],
        containers: [
          {
            key: navigationRootContainerKey(catalogKey, "projects"),
            owner: { kind: "resource_root", slot: "projects" },
            children: [projectSummaryKey],
          },
        ],
      },
    );
    const projectEntityKey = scopedEntityKey(projectKey, "2");
    const currentKey = scopedEntityKey(projectKey, "3");
    const recentKey = scopedEntityKey(projectKey, "4");
    const root = normalizedResource(
      projectKey,
      { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
      {
        metadata: { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
        entities: [
          { key: projectEntityKey, kind: "project", value: { key: "p" } },
          sessionEntity(
            currentKey,
            summary({
              ref: "current",
              session_id: "current",
              title: "Current",
              created_at: "2026-01-01T00:00:00Z",
            }),
          ),
          sessionEntity(
            recentKey,
            summary({
              ref: "recent",
              session_id: "recent",
              title: "Recent",
              created_at: "2026-06-01T00:00:00Z",
            }),
          ),
        ],
        containers: [
          {
            key: navigationOwnedContainerKey(projectEntityKey, "current"),
            owner: { kind: "entity", entityKey: projectEntityKey, slot: "current" },
            children: [currentKey],
          },
          {
            key: navigationOwnedContainerKey(projectEntityKey, "recent"),
            owner: { kind: "entity", entityKey: projectEntityKey, slot: "recent" },
            children: [recentKey],
          },
          {
            key: navigationOwnedContainerKey(projectEntityKey, "archived"),
            owner: { kind: "entity", entityKey: projectEntityKey, slot: "archived" },
            children: [],
          },
          childContainer(currentKey),
          childContainer(recentKey),
        ],
      },
    );
    installState([catalog, root]);
    const adapted = adaptNavigationResources(navigationStore.getState());
    expect(adapted.projects[0]?.sessions.map((row) => row.title)).toEqual(["Recent", "Current"]);
  });
  test("toasts a global overflow failure and permits a deterministic retry", async () => {
    const page = resource(
      { kind: "section", section: "live", offset: 1, limit: 50 },
      { generation_id: "g1", revision: 1, sessions: [], remaining: 0, truncated: false },
    );
    // A read can fail two ways: the promise rejects, or it resolves the page
    // with the failure recorded on it. Both must reach the toast, and both
    // leave the row in place so this same control retries.
    const loadSection = vi
      .fn()
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce({ ...page, error: new Error("offline") })
      .mockResolvedValue(page);
    installState([sectionResource("live", [summary({ title: "Live" })], 3)]);
    navigationStore.setState({ loadSection });
    render(<Rail />);
    const older = screen.getByText("+3 older");
    fireEvent.click(older);
    await act(async () => undefined);
    expect(toastKinds()).toEqual(["error"]);
    fireEvent.click(older);
    await act(async () => undefined);
    // The page that resolved with its error recorded is the shape the store
    // really uses, and it reports as loudly as a rejection.
    expect(toastKinds()).toEqual(["error", "error"]);
    fireEvent.click(older);
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledTimes(3);
    // The third read was clean: it raised nothing.
    expect(toastKinds()).toEqual(["error", "error"]);
  });
  test("toasts a project overflow failure and retries the same canonical page", async () => {
    const loadProjectPage = vi.fn().mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(undefined);
    installState([
      catalogResource([{ key: "p", name: "Project", session_count: 3 }]),
      projectResource("p", [summary({ title: "Current" })], 2),
    ]);
    navigationStore.setState({ loadProjectPage });
    render(<Rail />);
    fireEvent.click(screen.getByText("Project"));
    const older = screen.getByText("+2 older");
    fireEvent.click(older);
    await act(async () => undefined);
    expect(getToasts().some((toast) => /Couldn't load older sessions/i.test(toast.text))).toBe(true);
    fireEvent.click(older);
    await act(async () => undefined);
    expect(loadProjectPage).toHaveBeenCalledTimes(2);
  });
  test("deduplicates overlapping pin pages and keeps the first descriptor count", () => {
    const duplicate = summary({ ref: "pin", title: "first" });
    const later = summary({ ref: "pin", title: "later" });
    installState([
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          pin_sections: [
            { id: "p", name: "Pins", count: 4 },
            { id: "p", name: "Later", count: 9 },
          ],
          remaining: 0,
        },
      ),
      resource(
        { kind: "pin_section", sectionId: "p", offset: 0, limit: 1 },
        { generation_id: "g1", revision: 1, sessions: [duplicate], remaining: 1, truncated: true },
      ),
      resource(
        { kind: "pin_section", sectionId: "p", offset: 1, limit: 1 },
        { generation_id: "g1", revision: 1, sessions: [later], remaining: 0, truncated: false },
      ),
    ]);
    const pins = adaptNavigationResources(navigationStore.getState()).pinSections;
    expect(pins).toHaveLength(1);
    expect(pins[0]).toMatchObject({ id: "p", name: "Pins", member_count: 4 });
    expect(pins[0]?.sessions.map((row) => row.title)).toEqual(["first"]);
  });
  test("keeps a dormant durable section out of the visible rail", () => {
    installState([
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          pin_sections: [{ id: "dormant", name: "Dormant", count: 2 }],
          remaining: 0,
        },
      ),
      resource(
        { kind: "pin_section", sectionId: "dormant", offset: 0, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: [], remaining: 0, truncated: false },
      ),
    ]);
    expect(adaptNavigationResources(navigationStore.getState()).pinSections).toEqual([]);
  });
  test("tracks an empty section before converging its first pin assignment", async () => {
    const row = summary({ title: "First pin" });
    const order: string[] = [];
    const trackPinSection = vi.fn((sectionID: string) => order.push(`track:${sectionID}`));
    const applyNavigationMutation = vi.fn(async () => {
      order.push("apply");
      navigationStore.setState((state) => {
        const resources = new Map(state.resources);
        const loaded = resource(
          { kind: "pin_section", sectionId: "empty", offset: 0, limit: 50 },
          { generation_id: "g1", revision: 2, sessions: [row], remaining: 0, truncated: false },
        );
        resources.set(keyID(loaded.key), loaded);
        return { resources, visibleResourceKeys: new Set([...state.visibleResourceKeys, keyID(loaded.key)]) };
      });
    });
    installState([
      sectionResource("live", [row]),
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "empty", name: "Empty", count: 0 }], remaining: 0 },
      ),
    ]);
    navigationStore.setState({
      trackPinSection,
      applyNavigationMutation,
      loadPinCatalogPages: vi.fn().mockResolvedValue(undefined),
    });
    const client = new FakeClient();
    client.on("evener/session-pin/assign", () => ({
      ok: true,
      changed: true,
      assignment: { sessionRef: row.ref, section: { id: "empty", name: "Empty", memberCount: 1 } },
      navigation: {
        generation_id: "g1",
        targets: [{ kind: "pin_section", sectionId: "empty", revision: 2 }],
      },
    }));

    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for first pin/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Pin this session…" }));
    fireEvent.click(await screen.findByRole("button", { name: "Empty" }));
    await act(async () => undefined);

    expect(order).toEqual(["track:empty", "apply"]);
    const pinnedSection = screen.getByRole("heading", { name: "Empty" }).closest("section");
    if (!pinnedSection) throw new Error("pinned section missing");
    expect(within(pinnedSection).getByText("First pin")).toBeTruthy();
  });
  test("a settled gone v2 location consumes reveal without another lookup", async () => {
    const key = { kind: "location", ref: "local:gone-reveal" } as const;
    const present = normalizedResource(key, null, {
      metadata: {},
      entities: [],
      containers: [
        {
          key: navigationRootContainerKey(key, "session"),
          owner: { kind: "resource_root", slot: "session" },
          children: [],
        },
      ],
    });
    const gone = { ...present, data: null, normalized: { ...present.normalized!, presence: "gone" as const } };
    const lookupLocation = vi.fn().mockResolvedValue(gone);
    const consumed = vi.fn();
    installState([gone as ResourceState]);
    navigationStore.setState({ mode: "v3", lookupLocation });

    const view = render(<Rail revealTarget="local:gone-reveal" onRevealConsumed={consumed} />);
    await act(async () => undefined);
    view.rerender(<Rail revealTarget="local:gone-reveal" onRevealConsumed={consumed} />);
    await act(async () => undefined);

    expect(lookupLocation).not.toHaveBeenCalled();
    expect(consumed).toHaveBeenCalledTimes(1);
    expect(navigationStore.getState().resources.has(keyID(gone.key))).toBe(false);
  });

  test("uses location lookup to reveal an unloaded project rather than scanning a tree", async () => {
    const lookupLocation = vi.fn().mockResolvedValue(undefined);
    installState([
      sectionResource("live", [summary({ ref: "live", title: "Live" })]),
      catalogResource([{ key: "p", name: "Proj", session_count: 1 }]),
    ]);
    navigationStore.setState({ lookupLocation });
    const consumed = vi.fn();
    render(<Rail revealTarget="deep-ref" onRevealConsumed={consumed} />);
    await act(async () => undefined);
    expect(lookupLocation).toHaveBeenCalledWith("deep-ref", "retained");
    expect(consumed).not.toHaveBeenCalled();
  });
  test("a pending reveal survives StrictMode's retirement of its first lookup", async () => {
    const target = "local:strict-reveal";
    const client = new FakeClient();
    const requested = deferred<void>();
    const reply = deferred<void>();
    client.on("evener/navigation/read", async (params) => {
      if (params.resource === "location") {
        requested.resolve();
        await reply.promise;
        return { status: "gone", generationId: "g1", revision: 1, etag: '"gone"' };
      }
      return wireSnapshot(params, emptyManifest(), '"empty"', 1, "g1");
    });
    const consumed = vi.fn();
    const dispose = initNavigation(client, capability("g1"));
    try {
      renderUI(<Rail revealTarget={target} onRevealConsumed={consumed} />, {
        reactStrictMode: true,
        wrapper: ({ children }) => <ClientProvider client={client}>{children}</ClientProvider>,
      });
      await act(async () => requested.promise);
      await act(async () => reply.resolve());
      await waitFor(() => expect(consumed).toHaveBeenCalledTimes(1));
      expect(navigationStore.getState().resources.has(keyID({ kind: "location", ref: target }))).toBe(false);
    } finally {
      act(dispose);
    }
  });
  test("retries a failed deferred location lookup for the same reveal target", async () => {
    const firstLookup = deferred<unknown>();
    const lookupLocation = vi.fn().mockReturnValueOnce(firstLookup.promise).mockResolvedValueOnce(undefined);
    installState([sectionResource("live", [summary({ ref: "live", title: "Live" })])]);
    navigationStore.setState({ lookupLocation });
    render(<Rail revealTarget="retry-ref" />);
    await act(async () => undefined);
    expect(lookupLocation).toHaveBeenCalledTimes(1);

    await act(async () => {
      firstLookup.reject(new Error("offline"));
      await firstLookup.promise.catch(() => undefined);
    });
    act(() => {
      navigationStore.setState({ resources: new Map(navigationStore.getState().resources) });
    });
    await act(async () => undefined);

    expect(lookupLocation).toHaveBeenCalledTimes(2);
    expect(lookupLocation).toHaveBeenLastCalledWith("retry-ref", "retained");
  });
  test("an old target's rejected resource request cannot clear the newer target's same-key guard", async () => {
    const oldRequest = deferred<unknown>();
    const currentRequest = deferred<unknown>();
    const loadSection = vi
      .fn()
      .mockReturnValueOnce(oldRequest.promise)
      .mockReturnValueOnce(currentRequest.promise)
      .mockResolvedValue(undefined);
    const oldLocation = resource(
      { kind: "location", ref: "old-ref" },
      {
        generation_id: "g1",
        revision: 1,
        ref: "old-ref",
        top_level_ref: "old-ref",
        top_level: true,
        tier: "live",
        session: summary({ ref: "old-ref" }),
      },
    );
    const currentLocation = resource(
      { kind: "location", ref: "current-ref" },
      {
        generation_id: "g1",
        revision: 1,
        ref: "current-ref",
        top_level_ref: "current-ref",
        top_level: true,
        tier: "live",
        session: summary({ ref: "current-ref" }),
      },
    );
    installState([oldLocation, currentLocation]);
    navigationStore.setState({ loadSection });
    const view = render(<Rail revealTarget="old-ref" />);
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledTimes(1);

    view.rerender(<Rail revealTarget="current-ref" />);
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledTimes(2);

    await act(async () => {
      oldRequest.reject(new Error("old request failed"));
      await oldRequest.promise.catch(() => undefined);
    });
    act(() => {
      navigationStore.setState({ resources: new Map(navigationStore.getState().resources) });
    });
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledTimes(2);

    await act(async () => {
      currentRequest.reject(new Error("current request failed"));
      await currentRequest.promise.catch(() => undefined);
    });
    act(() => {
      navigationStore.setState({ resources: new Map(navigationStore.getState().resources) });
    });
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledTimes(3);
  });
  test("routes empty-model location reveals to pin catalog/section and needs-you resources", async () => {
    const loadPinCatalog = vi.fn().mockResolvedValue(undefined);
    const loadPinSection = vi.fn().mockResolvedValue(undefined);
    const loadSection = vi.fn().mockResolvedValue(undefined);
    const pinLocation = resource(
      { kind: "location", ref: "pin-ref" },
      {
        generation_id: "g1",
        revision: 1,
        ref: "pin-ref",
        top_level_ref: "pin-ref",
        top_level: true,
        pin_section_id: "pins",
        session: summary({ ref: "pin-ref" }),
      },
    );
    installState([pinLocation]);
    navigationStore.setState({ loadPinCatalog, loadPinSection, loadSection });
    render(<Rail revealTarget="pin-ref" />);
    await act(async () => undefined);
    expect(loadPinCatalog).toHaveBeenCalledTimes(1);
    expect(loadPinSection).toHaveBeenCalledWith("pins");
    expect(loadSection).not.toHaveBeenCalled();
  });
  test("routes a global location to needs-you instead of always loading Live", async () => {
    const loadSection = vi.fn().mockResolvedValue(undefined);
    const location = resource(
      { kind: "location", ref: "needs-ref" },
      {
        generation_id: "g1",
        revision: 1,
        ref: "needs-ref",
        top_level_ref: "needs-ref",
        top_level: true,
        tier: "needs_you",
        session: summary({ ref: "needs-ref" }),
      },
    );
    installState([location]);
    navigationStore.setState({ loadSection });
    render(<Rail revealTarget="needs-ref" />);
    await act(async () => undefined);
    expect(loadSection).toHaveBeenCalledWith("needs_you");
  });
  test("scrolls and consumes a rendered reveal target exactly once across resource updates", async () => {
    const originalScroll = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollIntoView");
    if (!originalScroll) {
      Object.defineProperty(HTMLElement.prototype, "scrollIntoView", {
        configurable: true,
        value: () => undefined,
        writable: true,
      });
    }
    const scroll = vi.spyOn(HTMLElement.prototype, "scrollIntoView").mockImplementation(() => undefined);
    const location = resource(
      { kind: "location", ref: "target" },
      {
        generation_id: "g1",
        revision: 1,
        ref: "target",
        top_level_ref: "target",
        top_level: true,
        tier: "live",
        session: summary({ ref: "target", title: "Target" }),
      },
    );
    installState([location]);
    const consumed = vi.fn();
    try {
      const view = render(<Rail revealTarget="target" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(consumed).toHaveBeenCalledTimes(0);
      const live = sectionResource("live", [summary({ ref: "target", title: "Target" })]);
      const nextResources = new Map<string, ResourceState>([
        [keyID(location.key), location],
        [keyID(live.key), live],
      ]);
      await act(async () => {
        navigationStore.setState({ resources: nextResources, visibleResourceKeys: new Set([...nextResources.keys()]) });
      });
      await act(async () => {
        navigationStore.setState({ attention: { changed: [], summary: { needsYou: 0, error: 0, working: 0 } } });
      });
      expect(scroll).toHaveBeenCalledTimes(1);
      expect(consumed).toHaveBeenCalledTimes(1);
      view.rerender(<Rail revealTarget="target" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(scroll).toHaveBeenCalledTimes(1);
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      scroll.mockRestore();
      if (originalScroll) Object.defineProperty(HTMLElement.prototype, "scrollIntoView", originalScroll);
      else delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
    }
  });
  test("authoritative missing reveal consumes once and a changed target re-arms", async () => {
    const consumed = vi.fn();
    const first = resource(
      { kind: "location", ref: "missing" },
      { generation_id: "g1", revision: 1, ref: "missing", top_level_ref: "missing" },
    );
    const second = resource(
      { kind: "location", ref: "missing-2" },
      { generation_id: "g1", revision: 1, ref: "missing-2", top_level_ref: "missing-2" },
    );
    installState([first, second]);
    const view = render(<Rail revealTarget="missing" onRevealConsumed={consumed} />);
    await act(async () => undefined);
    view.rerender(<Rail revealTarget="missing" onRevealConsumed={consumed} />);
    await act(async () => undefined);
    expect(consumed).toHaveBeenCalledTimes(1);
    view.rerender(<Rail revealTarget="missing-2" onRevealConsumed={consumed} />);
    await act(async () => undefined);
    expect(consumed).toHaveBeenCalledTimes(2);
  });
  test("loads a project catalog and root from an empty-model project location", async () => {
    const loadCatalog = vi.fn().mockResolvedValue(undefined);
    const loadProject = vi.fn().mockResolvedValue(undefined);
    const location = resource(
      { kind: "location", ref: "project-ref" },
      {
        generation_id: "g1",
        revision: 1,
        ref: "project-ref",
        top_level_ref: "project-ref",
        top_level: true,
        project_key: "p",
        tier: "current",
        session: summary({ ref: "project-ref" }),
      },
    );
    installState([location]);
    navigationStore.setState({ loadCatalog, loadProject });
    render(<Rail revealTarget="project-ref" />);
    await act(async () => undefined);
    expect(loadCatalog).toHaveBeenCalledWith("projects");
    expect(loadProject).toHaveBeenCalledWith("p");
  });
  test("preserves last-good rows when a project resource is stale with an error", () => {
    const loaded = {
      ...projectResource("p", [summary({ title: "Last good" })]),
      stale: true,
      error: new Error("offline"),
    };
    installState([catalogResource([{ key: "p", name: "Proj", session_count: 1 }]), loaded]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    expect(screen.getByText("Last good")).toBeTruthy();
  });
  test("a graph-native project refresh error rerenders only its row and retries exactly that project", async () => {
    const catalogKey = { kind: "catalog", catalog: "projects", offset: 0, limit: 100 } as const;
    const affectedSummary = { key: "p", name: "Affected", session_count: 1, default_expanded: true };
    const siblingSummary = { key: "q", name: "Sibling", session_count: 1, default_expanded: true };
    const affectedSummaryKey = scopedEntityKey(catalogKey, "1");
    const siblingSummaryKey = scopedEntityKey(catalogKey, "2");
    const catalog = normalizedResource(
      catalogKey,
      { projects: [affectedSummary, siblingSummary] },
      {
        metadata: {},
        entities: [
          { key: affectedSummaryKey, kind: "project", value: affectedSummary },
          { key: siblingSummaryKey, kind: "project", value: siblingSummary },
        ],
        containers: [
          {
            key: navigationRootContainerKey(catalogKey, "projects"),
            owner: { kind: "resource_root", slot: "projects" },
            children: [affectedSummaryKey, siblingSummaryKey],
          },
        ],
      },
    );
    const affectedRoot = graphProjectResource(
      "p",
      "3",
      "4",
      summary({ ref: "local:affected", session_id: "affected", title: "Last good affected child" }),
    );
    const siblingRoot = graphProjectResource(
      "q",
      "5",
      "6",
      summary({ ref: "local:sibling", session_id: "sibling", title: "Unrelated child" }),
    );
    installState([catalog, affectedRoot, siblingRoot]);
    const loadProject = vi.fn().mockResolvedValue(undefined);
    navigationStore.setState({ loadProject });

    const beforeState = navigationStore.getState();
    const beforeGraph = affectedRoot.normalized?.graph;
    const beforeProject = adaptNavigationResources(beforeState).projects[0];
    const stableLookup = (_id: string, defaultExpanded: boolean) => defaultExpanded;
    const beforeNode = projectNodes(adaptNavigationResources(beforeState).projects, stableLookup)[0];
    const observer = vi.fn();
    render(
      <RailRenderObserver value={observer}>
        <Rail />
      </RailRenderObserver>,
    );
    expect(screen.getByText("Last good affected child")).toBeTruthy();
    expect(screen.getByText("Unrelated child")).toBeTruthy();
    observer.mockClear();

    act(() => {
      const resources = new Map(navigationStore.getState().resources);
      resources.set(keyID(affectedRoot.key), {
        ...affectedRoot,
        stale: true,
        error: new Error("refresh failed"),
      });
      navigationStore.setState({ resources });
    });

    const afterState = navigationStore.getState();
    const failedRoot = afterState.resources.get(keyID(affectedRoot.key));
    const afterProjects = adaptNavigationResources(afterState).projects;
    const afterProject = afterProjects[0];
    const afterNode = projectNodes(afterProjects, stableLookup)[0];
    expect(failedRoot?.normalized?.graph).toBe(beforeGraph);
    expect(afterProject).toBe(beforeProject);
    expect(afterNode).toBe(beforeNode);
    expect(afterNode?.children[0]).toBe(beforeNode?.children[0]);
    expect(screen.getByText("Last good affected child")).toBeTruthy();
    expect(screen.getByText("Unrelated child")).toBeTruthy();
    expect(observer).toHaveBeenCalledTimes(1);
    expect(observer).toHaveBeenCalledWith("projectnode:p");
    expect(observer).not.toHaveBeenCalledWith("navigation:project:p:current:local:affected");
    expect(observer).not.toHaveBeenCalledWith("projectnode:q");
    expect(observer).not.toHaveBeenCalledWith("navigation:project:q:current:local:sibling");

    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledTimes(1);
    expect(loadProject).toHaveBeenCalledWith("p");
  });
  test("persists a project row's expansion under its node key", () => {
    installState([catalogResource([{ key: "p", name: "Proj", session_count: 1 }])]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    expect(localStorage.getItem(EXPANSION_STORAGE_KEY)).toContain("projectnode:p");
  });
  async function openArchiveMenu(row: NavigationSessionSummary) {
    await screen.findByText(row.title);
    const trigger = document.querySelector(`[data-session-actions-ref="${row.ref}"]`);
    if (!trigger) throw new Error(`Missing action trigger for ${row.ref}`);
    fireEvent.click(trigger);
  }
  const archiveReceipts = ["failed target", "broadcast-first", "unheld location", "missing placement"];
  test.each([...archiveReceipts, "slow Live", "failed Live", "late broadcast"])(
    "session archive releases its hide after %s",
    async (scenario) => {
      const client = new FakeClient("ready");
      const gate = deferred<void>();
      const target = { kind: "section" as const, section: "live" as const, revision: 2 };
      const invalidate = (sequence: number) =>
        client.emitNotification(
          navigationInvalidatedNotification({
            generationId: "g1",
            sequence,
            targets: [target],
          }),
        );
      let saved = false;
      let recovered = false;
      const row = summary();
      const port = new ArchiveRecordingPort();
      setTranscriptCachePortForTests(port);
      const late = scenario === "late broadcast" ? deferred<void>() : undefined;
      const slowLive = scenario === "slow Live" || scenario === "failed Live" || !!late;
      const broadcast = scenario === "broadcast-first" || slowLive;
      const held = scenario === "failed target" || broadcast;
      let reads = 0;
      client.on("evener/navigation/read", async (params) => {
        if (params.resource === "manifest")
          return wireSnapshot(params, manifest({ catalogs: emptyManifest().catalogs }), '"m"', 1, "g1");
        if (params.resource === "location") {
          reads++;
          if (saved && late) await late.promise;
          if (saved && !slowLive) await gate.promise;
          if (scenario === "missing placement") return wireSnapshot(params, {}, '"incomplete"', 2, "g1");
          return wireSnapshot(params, { session: { ...row, archived: saved } }, `"${saved}"`, saved ? 2 : 1, "g1");
        }
        if (params.resource !== "section") throw new Error(params.resource);
        if (saved && !recovered && slowLive) {
          await gate.promise;
          if (scenario === "failed Live") throw new Error("transport unavailable");
          return wireSnapshot(params, { sessions: [] }, '"empty"', 2, "g1");
        }
        if (saved && !recovered && scenario === "failed target") throw new Error("transport unavailable");
        return wireSnapshot(params, { sessions: recovered ? [] : [row] }, `"${saved}"`, saved ? 2 : 1, "g1");
      });
      client.on("evener/archive/set", () => {
        saved = true;
        if (broadcast && !late) invalidate(1);
        return {
          ok: true,
          navigation: { generation_id: "g1", targets: broadcast ? [] : [target] },
        };
      });
      connectionStore.getState().connect(client);
      const dispose = initNavigation(client, capability("g1"));
      onTestFinished(dispose);
      const release = held ? navigationStore.getState().retainLocation(row.ref) : undefined;
      if (release) onTestFinished(release);
      if (held) await navigationStore.getState().lookupLocation(row.ref, "retained");
      render(<Rail />);
      await openArchiveMenu(row);
      fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
      await act(async () => undefined);
      const live = () =>
        [...navigationStore.getState().resources.values()].find((entry) => entry.key.kind === "section");
      if (late) {
        expect(reads).toBe(2);
        expect(live()).toMatchObject({ loading: false, stale: false });
        await act(async () => invalidate(1));
        await act(async () => late.resolve());
        expect(reads).toBe(3);
      }
      if (slowLive) {
        const placement = navigationStore.getState().resources.get(keyID({ kind: "location", ref: row.ref }));
        expect(placement).toMatchObject({ loading: false, stale: false, data: { session: { archived: true } } });
        expect(live()?.loading).toBe(true);
        expect.soft(document.querySelector(`[data-session-actions-ref="${row.ref}"]`)).toBeNull();
      }
      if (scenario !== "failed target") expect.soft(screen.queryByText(row.title)).toBeNull();
      else expect.soft(screen.queryByText(row.title)).toBeTruthy();
      expect.soft(port.calls).toEqual([]);
      await act(async () => gate.resolve());
      if (scenario === "slow Live" || late) expect.soft(screen.queryByText(row.title)).toBeNull();
      else expect.soft(screen.queryByText(row.title)).toBeTruthy();
      const pending = scenario === "failed target" || scenario === "missing placement" || scenario === "failed Live";
      expect.soft(toastKinds()).toEqual(pending ? ["info"] : []);
      expect.soft(port.calls).toEqual(pending ? [] : [{ refs: [row.ref, "a"], archived: true }]);
      if (!held) expect(reads).toBe(1);
      if (scenario === "failed target" || scenario === "failed Live") expect(live()?.error).toBeInstanceOf(Error);
      recovered = true;
      await act(async () => invalidate(broadcast ? 2 : 1));
      expect(live()?.error).toBeNull();
      expect(screen.queryByText(row.title)).toBeNull();
      expect(client.calls.filter((call) => call.method === "evener/archive/set")).toHaveLength(1);
      if (release) act(release);
      expect(navigationStore.getState().resources.has(keyID({ kind: "location", ref: row.ref }))).toBe(false);
    },
  );
  test("session archive joins its project read without waiting for unrelated placement", async () => {
    const client = new FakeClient("ready");
    const row = summary();
    const unrelated = summary({ ref: "local:b", session_id: "b" });
    const project = { key: "p", name: row.project, session_count: 1, default_expanded: true };
    const owner = deferred<void>();
    const other = deferred<void>();
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    let saved = false;
    let projectReads = 0;
    client.on("evener/navigation/read", async (params) => {
      if (params.resource === "manifest")
        return wireSnapshot(params, manifest({ sections: emptyManifest().sections }), '"m"', 1, "g1");
      if (params.resource === "catalog")
        return wireSnapshot(params, { projects: [project], remaining: 0 }, '"c"', 1, "g1");
      if (params.resource === "location") {
        if (params.ref === unrelated.ref) await other.promise;
        const session = params.ref === unrelated.ref ? unrelated : { ...row, archived: true };
        return wireSnapshot(params, { session }, '"l"', 2, "g1");
      }
      if (params.resource !== "project") throw new Error(params.resource);
      projectReads++;
      if (saved) await owner.promise;
      return wireSnapshot(
        params,
        projectResource(project.key, saved ? [] : [row]).data,
        `"${saved}"`,
        saved ? 2 : 1,
        "g1",
      );
    });
    client.on("evener/archive/set", () => {
      saved = true;
      client.emitNotification(
        navigationInvalidatedNotification({
          generationId: "g1",
          sequence: 1,
          targets: [{ kind: "project", projectKey: project.key, revision: 2 }],
        }),
      );
      return { ok: true, navigation: { generation_id: "g1", targets: [] } };
    });
    connectionStore.getState().connect(client);
    onTestFinished(initNavigation(client, capability("g1")));
    const unrelatedRead = navigationStore.getState().lookupLocation(unrelated.ref);
    render(<Rail />);
    await openArchiveMenu(row);
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
    await act(async () => undefined);
    expect(projectReads).toBe(2);
    expect.soft(screen.queryByText(row.title)).toBeNull();
    expect.soft(port.calls).toEqual([]);
    await act(async () => owner.resolve());
    expect(navigationStore.getState().resources.get(keyID({ kind: "location", ref: unrelated.ref }))?.loading).toBe(
      true,
    );
    expect.soft(port.calls).toEqual([{ refs: [row.ref, "a"], archived: true }]);
    expect(toastKinds()).toEqual([]);
    await act(async () => {
      other.resolve();
      await unrelatedRead;
    });
    expect(projectReads).toBe(2);
    expect(client.calls.filter((call) => call.method === "evener/archive/set")).toHaveLength(1);
  });
  test("session archive expires its hide across superseded location reads", async () => {
    const client = new FakeClient("ready");
    const row = summary();
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    const location = () => navigationStore.getState().resources.get(keyID({ kind: "location", ref: row.ref }));
    let gate = deferred<void>();
    let revision = 1;
    let reads = 0;
    client.on("evener/navigation/read", async (params) => {
      if (params.resource === "manifest")
        return wireSnapshot(params, manifest({ catalogs: emptyManifest().catalogs }), `"m${revision}"`, revision, "g1");
      if (params.resource === "section") return wireSnapshot(params, { sessions: [row] }, '"live"', 1, "g1");
      if (params.resource !== "location") throw new Error(params.resource);
      reads++;
      await gate.promise;
      return wireSnapshot(params, { session: { ...row, archived: true } }, '"archived"', 2, "g1");
    });
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    onTestFinished(initNavigation(client, capability("g1")));
    render(<Rail />);
    await openArchiveMenu(row);
    expect(location()).toBeUndefined();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
    try {
      fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
      await act(async () => undefined);
      const step = NAVIGATION_INVALIDATION_TIMEOUT_MS / 4;
      for (const sequence of [1, 2, 3]) {
        expect(reads).toBe(sequence);
        await act(async () => {
          await vi.advanceTimersByTimeAsync(step);
          revision++;
          client.emitNotification(
            navigationInvalidatedNotification({
              generationId: "g1",
              sequence,
              targets: [{ kind: "manifest", revision }],
            }),
          );
          gate.resolve();
          gate = deferred<void>();
        });
        expect(location()?.loading).toBe(true);
        expect(screen.queryByText(row.title)).toBeNull();
      }
      expect(reads).toBe(4);
      expect(toastKinds()).toEqual([]);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(step);
      });
      expect.soft(location()).toBeUndefined();
      expect.soft(screen.queryByText(row.title)).toBeTruthy();
      expect.soft(toastKinds()).toEqual(["info"]);
      expect.soft(port.calls).toEqual([]);
      await act(async () => gate.resolve());
      expect.soft(port.calls).toEqual([]);
      expect(location()).toBeUndefined();
      expect(reads).toBe(4);
      expect(client.calls.filter((call) => call.method === "evener/archive/set")).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });
  test("session archive deadline stops refreshing a closed location after its convergence stops waiting", async () => {
    const client = new FakeClient("ready");
    const row = summary();
    let saved = false;
    let holdLocation = false;
    const gate = deferred<void>();
    let revision = 1;
    let reads = 0;
    client.on("evener/navigation/read", async (params) => {
      if (params.resource === "manifest")
        return wireSnapshot(params, manifest({ catalogs: emptyManifest().catalogs }), '"m"', revision, "g1");
      if (params.resource === "section") return wireSnapshot(params, { sessions: [row] }, '"live"', 1, "g1");
      if (params.resource !== "location") throw new Error(params.resource);
      reads++;
      if (holdLocation) await gate.promise;
      return wireSnapshot(params, { session: { ...row, archived: saved } }, `"loc-${reads}"`, reads, "g1");
    });
    client.on("evener/archive/set", () => {
      saved = true;
      return { ok: true, navigation: { generation_id: "g1", targets: [{ kind: "manifest" }] } };
    });
    connectionStore.getState().connect(client);
    onTestFinished(initNavigation(client, capability("g1")));
    const release = navigationStore.getState().retainLocation(row.ref);
    onTestFinished(release);
    await navigationStore.getState().lookupLocation(row.ref, "retained");
    render(<Rail />);
    await openArchiveMenu(row);
    const location = () => navigationStore.getState().resources.get(keyID({ kind: "location", ref: row.ref }));
    expect(location()).toBeDefined();
    holdLocation = true;
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
    try {
      fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
      await act(async () => undefined);
      expect(reads).toBe(2);
      release();
      const step = NAVIGATION_INVALIDATION_TIMEOUT_MS / 4;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(step);
        revision++;
        client.emitNotification(
          navigationInvalidatedNotification({
            generationId: "g1",
            sequence: 1,
            targets: [{ kind: "manifest", revision }],
          }),
        );
      });
      expect(reads).toBe(2);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(step * 3);
      });
      expect.soft(location()).toBeUndefined();
      expect.soft(toastKinds()).toEqual(["info"]);
      await act(async () => {
        revision++;
        client.emitNotification(
          navigationInvalidatedNotification({
            generationId: "g1",
            sequence: 2,
            targets: [{ kind: "manifest", revision }],
          }),
        );
        gate.resolve();
      });
      expect(reads).toBe(2);
      expect(location()).toBeUndefined();
      expect(toastKinds()).toEqual(["info"]);
    } finally {
      vi.useRealTimers();
    }
  });
  test("retains an archive overlay through AppWire response and removes it at target convergence", async () => {
    let resolveConvergence!: () => void;
    const convergence = new Promise<void>((resolve) => {
      resolveConvergence = resolve;
    });
    const applyNavigationMutation = vi.fn(() => convergence);
    installState([sectionResource("live", [summary({ title: "Archivable", rename: true })])]);
    navigationStore.setState({ applyNavigationMutation });
    const client = new FakeClient();
    client.on("evener/archive/set", (params) => {
      // The BARE session_id for a local row (round eleven; round ten sent the
      // wire ref here, storing the decision under "local:a" - a key no reader
      // consults, since hubcore's decisionFor is called with the local node ID
      // and the bare LiveEntry.SessionID, and nothing expands "local:<id>" on
      // the archive path). This assertion used to be id: "local:a", which baked
      // in the wrong assumption instead of catching it.
      expect(params).toEqual({ kind: "session", id: "a", archived: true });
      return {
        ok: true,
        navigation: { generation_id: "g1", targets: [{ kind: "section", section: "live", revision: 2 }] },
      };
    });
    connectionStore.getState().connect(client);
    render(<Rail />);
    fireEvent.click(screen.getByRole("button", { name: /actions for archivable/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
    await act(async () => undefined);
    expect(screen.queryByText("Archivable")).toBeNull();
    expect(applyNavigationMutation).toHaveBeenCalledTimes(1);
    resolveConvergence();
    await act(async () => undefined);
    expect(screen.getByText("Archivable")).toBeTruthy();
  });
  // Component 06a's round-six finding (its rail half is this component's): the
  // archive mutation addressed the bare session_id, so a REMOTE row's decision
  // landed on an identity nothing consults - the row is read under its
  // host-qualified ref. The row menu now sends that canonical ref, while the
  // local test above sends its bare session_id: together they pin both branches
  // of archiveSessionIdentity, which is the key each row's read path consults.
  test("a remote row's archive addresses the host-qualified ref its decision is read under", async () => {
    installState([
      sectionResource("live", [
        summary({ ref: "buildbox:t1", host_id: "buildbox", session_id: "t1", title: "Remote row" }),
      ]),
    ]);
    navigationStore.setState({ applyNavigationMutation: vi.fn(() => Promise.resolve()) });
    const archiveParams: unknown[] = [];
    const client = new FakeClient();
    client.on("evener/archive/set", (params) => {
      archiveParams.push(params);
      return {
        ok: true,
        navigation: { generation_id: "g1", targets: [{ kind: "section", section: "live", revision: 2 }] },
      };
    });
    connectionStore.getState().connect(client);
    render(<Rail />);
    fireEvent.click(screen.getByRole("button", { name: /actions for remote row/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
    await act(async () => undefined);
    expect(archiveParams).toEqual([{ kind: "session", id: "buildbox:t1", archived: true }]);
  });
  // The two tests above pin what each row shape actually sends. This one pins
  // the contract they share, in the shape the read model consults it: a local
  // session's decision key is its bare session_id and a remote session's is its
  // host-qualified ref. One identity serves both menu directions - the same key
  // must find the decision when the row is archived and when it is restored.
  test("archiveSessionIdentity keys a session's decision by host, both directions", () => {
    expect(archiveSessionIdentity(summary())).toBe("a");
    expect(archiveSessionIdentity(summary({ ref: "buildbox:t1", host_id: "buildbox", session_id: "t1" }))).toBe(
      "buildbox:t1",
    );
  });
  test("rolls back a rejected AppWire archive and leaves the row visible with an error toast", async () => {
    installState([sectionResource("live", [summary({ title: "Rejectable" })])]);
    const client = new FakeClient();
    client.on("evener/archive/set", () => {
      throw new Error("denied");
    });
    connectionStore.getState().connect(client);
    render(<Rail />);
    fireEvent.click(screen.getByRole("button", { name: /actions for rejectable/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive" }));
    await act(async () => undefined);
    expect(screen.getByText("Rejectable")).toBeTruthy();
    expect(toastKinds()).toEqual(["error"]);
    expect(client.calls.filter((call) => call.method === "evener/archive/set")).toHaveLength(1);
  });

  test("a rail row's Overview action opens the session and the activity sidebar, never the old pane", async () => {
    // The chrome menu's twin: desktop Activity everywhere is the sidebar (the
    // zoom system's triage surface). The rail NAVIGATES, idempotently: open
    // the session pane, open the sidebar scoped to it, never toggle closed.
    resetActivitySidebarStoreForTests();
    try {
      installState([
        sectionResource("live", [summary({ ref: "local:active", session_id: "active", title: "Active" })]),
      ]);
      render(<Rail />);

      fireEvent.click(screen.getByRole("button", { name: /actions for active/i }));
      expect(screen.queryByRole("menuitem", { name: "Details" })).toBeNull();
      expect(screen.queryByRole("menuitem", { name: "Activity" })).toBeNull();
      fireEvent.click(screen.getByRole("menuitem", { name: "Overview" }));
      await waitFor(() => {
        expect(activitySidebarStore.getState().open).toBe(true);
      });
      expect(
        workspaceStore
          .getState()
          .panes.some((p) => p.type === "session" && (p.params as { ref?: string }).ref === "local:active"),
      ).toBe(true);
      expect(workspaceStore.getState().panes.map((pane) => pane.type)).toEqual(["session"]);
    } finally {
      // The reset updates a store the row subscribes to; unwrapped it lands
      // outside act and the teardown console guard reports it on this test.
      act(() => resetActivitySidebarStoreForTests());
    }
  });

  test("a rail row's Overview action on desktop preserves a retained Details placement", async () => {
    resetActivitySidebarStoreForTests();
    const restoreDetailsPane = registerPaneForTests({
      id: "sessionDetails",
      title: () => "details",
      component: lazy(() => Promise.resolve({ default: () => null })),
    });
    try {
      installState([
        sectionResource("live", [summary({ ref: "local:active", session_id: "active", title: "Active" })]),
      ]);
      const details = workspaceStore.getState().openPane("sessionDetails", { ref: "local:active" });
      render(<Rail />);

      fireEvent.click(screen.getByRole("button", { name: /actions for active/i }));
      fireEvent.click(screen.getByRole("menuitem", { name: "Overview" }));
      await waitFor(() => {
        expect(activitySidebarStore.getState().open).toBe(true);
      });
      expect(workspaceStore.getState().panes.find((pane) => pane.id === details)?.type).toBe("sessionDetails");
      expect(workspaceStore.getState().panes.map((pane) => pane.type)).toEqual(["sessionDetails", "session"]);
    } finally {
      restoreDetailsPane();
      act(() => resetActivitySidebarStoreForTests());
    }
  });

  test("a rail row's Overview action on mobile opens the new activity sidebar", async () => {
    const restoreViewport = installMobileViewport();
    resetActivitySidebarStoreForTests();
    try {
      installState([
        sectionResource("live", [summary({ ref: "local:active", session_id: "active", title: "Active" })]),
      ]);
      render(<Rail />);

      fireEvent.click(screen.getByRole("button", { name: /actions for active/i }));
      fireEvent.click(screen.getByRole("menuitem", { name: "Overview" }));
      await waitFor(() => expect(activitySidebarStore.getState().open).toBe(true));
      expect(workspaceStore.getState().panes.map((pane) => pane.type)).toEqual(["session"]);
    } finally {
      restoreViewport();
      act(() => resetActivitySidebarStoreForTests());
    }
  });

  test("operates the rendered resource-backed tree with keyboard focus, activation, and toggle", () => {
    window.history.replaceState({}, "", "/");
    // Session rows are leaves now: the tree's branch rows are projects (and
    // host groups), so the keyboard contract - expand, descend, activate,
    // return, collapse - plays out on a project and its flat session rows.
    installState([
      catalogResource([{ key: "p", name: "Project", session_count: 2 }]),
      projectResource("p", [
        summary({ ref: "local:parent", session_id: "parent", title: "Keyboard parent" }),
        summary({ ref: "local:child", session_id: "child", title: "Keyboard child" }),
      ]),
    ]);
    render(<Rail />);

    const projectRow = screen.getByRole("treeitem", { name: /^project/i });
    act(() => projectRow.focus());
    expect(document.activeElement).toBe(projectRow);
    expect(projectRow.getAttribute("aria-expanded")).toBe("false");

    fireEvent.keyDown(projectRow, { key: "ArrowRight" });
    expect(projectRow.getAttribute("aria-expanded")).toBe("true");
    const parentRow = screen.getByRole("treeitem", { name: /keyboard parent/i });
    fireEvent.keyDown(projectRow, { key: "ArrowRight" });
    expect(document.activeElement).toBe(parentRow);
    // A session row is a leaf: ArrowRight on it opens nothing and the row
    // carries no expanded state at all.
    fireEvent.keyDown(parentRow, { key: "ArrowRight" });
    expect(parentRow.getAttribute("aria-expanded")).toBeNull();
    const childRow = screen.getByRole("treeitem", { name: /keyboard child/i });
    fireEvent.keyDown(parentRow, { key: "ArrowDown" });
    expect(document.activeElement).toBe(childRow);

    fireEvent.keyDown(childRow, { key: "Enter" });
    expect(window.location.pathname).toBe("/s/local%3Achild");
    fireEvent.keyDown(childRow, { key: "ArrowLeft" });
    expect(document.activeElement).toBe(projectRow);
    fireEvent.keyDown(projectRow, { key: "ArrowLeft" });
    expect(projectRow.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("treeitem", { name: /keyboard child/i })).toBeNull();
  });

  test("the mobile drawer groups actions with its title and closes on the already-focused session", () => {
    const restoreViewport = installMobileViewport();
    resetMobileViewportForTests();
    try {
      installState([
        sectionResource("live", [summary({ ref: "local:active", session_id: "active", title: "Active" })]),
      ]);
      const paneId = workspaceStore.getState().openPane("session", { ref: "local:active" });
      expect(workspaceStore.getState().focusedPaneId).toBe(paneId);
      const onClose = vi.fn();
      render(<MobilePanel rail={<Rail scrollOwner="parent" />} open onClose={onClose} />);

      const drawer = screen.getByRole("dialog");
      const title = document.getElementById(drawer.getAttribute("aria-labelledby") ?? "");
      const header = title?.closest("header");
      const hide = within(drawer).getByRole("button", { name: "Hide Sessions" });
      const settings = within(drawer).getByTestId("rail-settings");
      expect(title).not.toBeNull();
      expect(header?.contains(hide)).toBe(true);
      expect(header?.contains(settings)).toBe(true);
      expect(hide.compareDocumentPosition(title!) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
      expect(title!.compareDocumentPosition(settings) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
      expect(within(drawer).queryByTestId("rail-search")).toBeNull();
      expect(within(drawer).queryByRole("button", { name: "Close" })).toBeNull();
      expect(within(drawer).getByRole("searchbox")).toBeTruthy();
      expect(within(drawer).queryByTestId("rail-brand")).toBeNull();
      const drawerMark = within(drawer).getByTestId("drawer-mark");
      expect(drawerMark.getAttribute("aria-hidden")).toBe("true");
      expect(header?.contains(drawerMark)).toBe(true);
      expect(drawerMark.compareDocumentPosition(hide) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
      expect(within(drawer).getByRole("searchbox").parentElement?.contains(drawerMark)).toBe(false);
      expect(within(drawer).getByTestId("rail").className.split(/\s+/)).toContain(railStyles.parentScrollRail);
      expect(within(drawer).getByTestId("rail").className.split(/\s+/)).not.toContain(
        railStyles.parentScrollRailCompact,
      );

      fireEvent.click(within(sectionRoot("Live")).getByText("Active"));

      expect(workspaceStore.getState().focusedPaneId).toBe(paneId);
      expect(onClose).toHaveBeenCalled();

      // In compactHeader mode (system toolbar / edge gutter), Rail drops the
      // 100% floor so the sticky brand bar introduces no phantom overflow.
      cleanup();
      render(<MobilePanel rail={<Rail scrollOwner="parent" />} open onClose={vi.fn()} compactHeader />);
      const compactDrawer = screen.getByRole("dialog");
      expect(within(compactDrawer).getByTestId("rail").className.split(/\s+/)).toContain(railStyles.parentScrollRail);
      expect(within(compactDrawer).getByTestId("rail").className.split(/\s+/)).toContain(
        railStyles.parentScrollRailCompact,
      );
    } finally {
      restoreViewport();
      resetMobileViewportForTests();
    }
  });

  test("a loading row is passive: keyboard activation persists no expansion override", () => {
    window.history.replaceState({}, "", "/");
    // An unloaded project starts collapsed, so expand it first to render its
    // loading placeholder.
    installState([catalogResource([{ key: "p", name: "Project", session_count: 2 }])]);
    render(<Rail />);

    const projectRow = screen.getByRole("treeitem", { name: /^project/i });
    act(() => projectRow.focus());
    fireEvent.keyDown(projectRow, { key: "ArrowRight" });
    expect(projectRow.getAttribute("aria-expanded")).toBe("true");

    const loadingRow = screen.getByRole("treeitem", { name: /loading/i });
    act(() => loadingRow.focus());
    // A loading row is a leaf with nothing to disclose, so neither the
    // activation key nor the expand chord may persist an override for it.
    fireEvent.keyDown(loadingRow, { key: "ArrowRight" });
    fireEvent.keyDown(loadingRow, { key: "Enter" });

    const persisted: Record<string, unknown> = JSON.parse(localStorage.getItem(EXPANSION_STORAGE_KEY) ?? "{}");
    const loadingOverrides = Object.keys(persisted).filter((id) => id.includes(":loading"));
    expect(loadingOverrides).toEqual([]);
  });
  test("routes rename through the rendered session menu and dialog", async () => {
    installState([sectionResource("live", [summary({ title: "Rename me", rename: true })])]);
    const client = new FakeClient();
    client.on("evener/thread/name/set", () => ({}));
    connectionStore.getState().connect(client);
    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for rename me/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "Rename" }));
    await act(async () => undefined);
    expect(client.calls).toContainEqual({
      method: "evener/thread/name/set",
      params: { ref: "local:a", name: "Renamed" },
    });
  });

  test("a project row's open dialog survives the root dropping its row", async () => {
    prefsStore.setState({ projectSessionOrder: "lastActivity" });
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    // The hub addresses each row's entity by its session identity, so a row
    // that leaves the root keeps the entity key it had in the earlier read.
    const digits: Record<string, string> = { busy: "2", renamed: "3", fresh: "4" };
    const activityRoot = (rows: NavigationSessionSummary[]) => {
      const key = { kind: "project", projectKey: "p", sortKey: "lastActivity" } as const;
      const projectEntityKey = scopedEntityKey(key, "1");
      const keyed = rows.map((row) => ({ row, key: scopedEntityKey(key, digits[row.session_id] ?? "9") }));
      return normalizedResource(
        key,
        {
          generation_id: "g1",
          revision: 1,
          key: "p",
          current: { sessions: rows, remaining: 0 },
          recent: { sessions: [], remaining: 0 },
          archived: { sessions: [], remaining: 0 },
          truncated: false,
        },
        {
          metadata: { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
          entities: [
            { key: projectEntityKey, kind: "project", value: { key: "p" } },
            ...keyed.map((entry) => sessionEntity(entry.key, entry.row)),
          ],
          containers: [
            {
              key: navigationOwnedContainerKey(projectEntityKey, "current"),
              owner: { kind: "entity" as const, entityKey: projectEntityKey, slot: "current" },
              children: keyed.map((entry) => entry.key),
            },
            ...(["recent", "archived"] as const).map((slot) => ({
              key: navigationOwnedContainerKey(projectEntityKey, slot),
              owner: { kind: "entity" as const, entityKey: projectEntityKey, slot },
              children: [],
            })),
            ...keyed.map((entry) => childContainer(entry.key)),
          ],
        },
      );
    };
    const renamed = summary({
      ref: "local:renamed",
      session_id: "renamed",
      title: "Rename me",
      rename: true,
      updated_at: "2026-01-01T00:00:00Z",
    });
    const busy = summary({
      ref: "local:busy",
      session_id: "busy",
      title: "Busy row",
      updated_at: "2026-12-01T00:00:00Z",
    });
    const fresh = summary({
      ref: "local:fresh",
      session_id: "fresh",
      title: "Fresh row",
      updated_at: "2026-12-02T00:00:00Z",
    });
    installState([catalogResource([{ key: "p", name: "Proj", session_count: 3 }]), activityRoot([busy, renamed])]);
    render(<Rail />);
    fireEvent.click(screen.getByText("Proj"));
    await act(async () => undefined);
    fireEvent.click(screen.getByRole("button", { name: /actions for rename me/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed" } });

    // A session below the cutoff finishes work and re-ranks the root, which
    // drops the row being edited out of the loaded rows.
    const reRanked = activityRoot([fresh, busy]);
    act(() => {
      navigationStore.setState((state) => ({
        resources: new Map([...state.resources, [keyID(reRanked.key), reRanked]]),
      }));
    });

    expect(screen.getByDisplayValue("Renamed")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /actions for rename me/i })).not.toBeNull();
  });
  test("keeps a project session's open rename dialog mounted when the recent-activity root arrives", async () => {
    resetPrefsStoreForTests();
    connectionStore.setState({ features: { navigationProjectSort: true } as never });
    const digits: Record<string, string> = { busy: "2", renamed: "3" };
    const projectRoot = (rows: NavigationSessionSummary[], sortKey?: "lastActivity") => {
      const key = { kind: "project", projectKey: "p", ...(sortKey ? { sortKey } : {}) } as const;
      const projectEntityKey = scopedEntityKey(key, "1");
      const keyed = rows.map((row) => ({ row, key: scopedEntityKey(key, digits[row.session_id] ?? "9") }));
      return normalizedResource(
        key,
        {
          generation_id: "g1",
          revision: 1,
          key: "p",
          current: { sessions: rows, remaining: 0 },
          recent: { sessions: [], remaining: 0 },
          archived: { sessions: [], remaining: 0 },
          truncated: false,
        },
        {
          metadata: { current_remaining: 0, recent_remaining: 0, archived_remaining: 0 },
          entities: [
            { key: projectEntityKey, kind: "project", value: { key: "p" } },
            ...keyed.map((entry) => sessionEntity(entry.key, entry.row)),
          ],
          containers: [
            {
              key: navigationOwnedContainerKey(projectEntityKey, "current"),
              owner: { kind: "entity" as const, entityKey: projectEntityKey, slot: "current" },
              children: keyed.map((entry) => entry.key),
            },
            ...(["recent", "archived"] as const).map((slot) => ({
              key: navigationOwnedContainerKey(projectEntityKey, slot),
              owner: { kind: "entity" as const, entityKey: projectEntityKey, slot },
              children: [],
            })),
            ...keyed.map((entry) => childContainer(entry.key)),
          ],
        },
      );
    };
    const renamed = summary({
      ref: "local:renamed",
      session_id: "renamed",
      title: "Rename me",
      rename: true,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-12-02T00:00:00Z",
    });
    const busy = summary({
      ref: "local:busy",
      session_id: "busy",
      title: "Busy row",
      created_at: "2026-06-01T00:00:00Z",
      updated_at: "2026-06-01T00:00:00Z",
    });
    installState([
      catalogResource([{ key: "p", name: "Proj", session_count: 2, default_expanded: true }]),
      projectRoot([busy, renamed]),
    ]);
    // Keep the activity-ordered read pending while the reader starts renaming.
    navigationStore.setState({ loadProject: vi.fn().mockResolvedValue(undefined) });
    render(<Rail />);
    await act(async () => undefined);

    // Switch to recent activity while the default-order rows are shown, then open
    // Rename on a session that appears in both orders and type an unsaved name.
    act(() => prefsStore.setState({ projectSessionOrder: "lastActivity" }));
    fireEvent.click(screen.getByRole("button", { name: /actions for rename me/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Unsaved draft" } });

    // The recent-activity root arrives with a different AppWire entity key scope
    // (/sort/lastActivity) for the same session ref.
    const arrived = projectRoot([renamed, busy], "lastActivity");
    act(() => {
      navigationStore.setState((state) => ({
        resources: new Map([...state.resources, [keyID(arrived.key), arrived]]),
      }));
    });

    expect(screen.getByDisplayValue("Unsaved draft")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /actions for rename me/i })).not.toBeNull();
  });
  test("routes project favorite through the rendered project menu", async () => {
    const applyNavigationMutation = vi.fn().mockResolvedValue(undefined);
    installState([catalogResource([{ key: "p", name: "Project", session_count: 0 }])]);
    navigationStore.setState({ applyNavigationMutation });
    const client = new FakeClient();
    client.on("evener/favorite/set", (params) => {
      expect(params).toEqual({ kind: "project", id: "p", favorited: true });
      return { ok: true, navigation: { generation_id: "g1", targets: [] } };
    });
    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for project/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    await act(async () => undefined);
    expect(client.calls).toEqual([
      { method: "evener/favorite/set", params: { kind: "project", id: "p", favorited: true } },
    ]);
    expect(applyNavigationMutation).toHaveBeenCalledTimes(1);
  });
  test("routes a remote project row's favorite and archive through its owning source", async () => {
    installState([catalogResource([{ key: "p", name: "Remote", session_count: 1, sources: ["host-a"] }])]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    client.on("evener/favorite/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for remote/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    await act(async () => undefined);
    fireEvent.click(screen.getByRole("button", { name: /actions for remote/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive project" }));
    await act(async () => undefined);

    expect(client.calls).toEqual([
      {
        method: "evener/favorite/set",
        params: { kind: "project", id: "p", favorited: true, source: "host-a" },
      },
      { method: "evener/archive/set", params: { kind: "project", id: "p", archived: true, source: "host-a" } },
    ]);
  });
  test("addresses every owner of a merged project row and omits the controller's own source", async () => {
    installState([catalogResource([{ key: "p", name: "Merged", session_count: 2, sources: ["local", "host-a"] }])]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for merged/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive project" }));
    await act(async () => undefined);

    // The tree archives a row only once every owning source archived it, so a
    // single-source request would leave the merged row exactly where it was.
    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", archived: true },
      { kind: "project", id: "p", archived: true, source: "host-a" },
    ]);
  });
  test("asks every owner of a merged project favorite and warns about the one that failed", async () => {
    installState([catalogResource([{ key: "p", name: "Merged", session_count: 2, sources: ["local", "host-a"] }])]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    client.on("evener/favorite/set", (params) => {
      if (params.source === "host-a") throw new Error("host-a favorite store unreachable");
      return { ok: true, navigation: { generation_id: "g1", targets: [] } };
    });
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for merged/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    await act(async () => undefined);

    // A partial fan-out is a commit for the owners that answered: the row's
    // decision is presented from the settled set and the failed owner is
    // named, instead of the whole update being reported as a clean failure.
    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", favorited: true },
      { kind: "project", id: "p", favorited: true, source: "host-a" },
    ]);
    expect(getToasts().some((toast) => /Favorite not updated everywhere: host-a did not answer/.test(toast.text))).toBe(
      true,
    );
    expect(getToasts().some((toast) => /Couldn't update favorite/.test(toast.text))).toBe(false);
  });
  test("warns about the owner a merged project archive could not reach", async () => {
    installState([catalogResource([{ key: "p", name: "Merged", session_count: 2, sources: ["local", "host-a"] }])]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    client.on("evener/archive/set", (params) => {
      if (params.source === "host-a") throw new Error("host-a archive store unreachable");
      return { ok: true, navigation: { generation_id: "g1", targets: [] } };
    });
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for merged/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive project" }));
    await act(async () => undefined);

    expect(
      getToasts().some((toast) => /Archive state not updated everywhere: host-a did not answer/.test(toast.text)),
    ).toBe(true);
  });
  test("a coalesced project row favorites and archives each member key with its own source", async () => {
    installState([
      catalogResource([
        {
          key: "synthetic",
          name: "Coalesced",
          session_count: 1,
          working_dir: "/repo/fallback",
          sources: ["local", "host-a"],
          members: [
            { key: "local-key", source: "local", working_dir: "/local/repo" },
            { key: "host-a-key", source: "host-a", working_dir: "/host/a/repo" },
          ],
        },
      ]),
    ]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    client.on("evener/favorite/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for coalesced/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    await act(async () => undefined);
    fireEvent.click(screen.getByRole("button", { name: /actions for coalesced/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive project" }));
    await act(async () => undefined);

    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "local-key", favorited: true },
      { kind: "project", id: "host-a-key", favorited: true, source: "host-a" },
      { kind: "project", id: "local-key", archived: true, workingDir: "/local/repo" },
      { kind: "project", id: "host-a-key", archived: true, source: "host-a" },
    ]);
  });
  test("refuses to delete a project row that a remote host also owns", async () => {
    installState([catalogResource([{ key: "p", name: "Merged", session_count: 2, sources: ["local", "host-a"] }])]);
    const client = new FakeClient();
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for merged/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete project…" }));
    await act(async () => undefined);

    expect(screen.queryByRole("dialog")).toBeNull();
    expect(client.calls.filter((call) => call.method === "evener/project/delete")).toEqual([]);
    expect(getToasts().some((toast) => /deletion is local-only/.test(toast.text))).toBe(true);
  });
  test("archiving a project reconciles its cached sessions from settled navigation", async () => {
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    const ref = "local:s1";
    installState([
      catalogResource([{ key: "p", name: "Project", session_count: 1 }]),
      projectResource("p", [summary({ ref })]),
      locationResource(ref, "p", "recent", false),
    ]);
    const settled = locationResource(ref, "p", "archived", true);
    navigationStore.setState({
      applyNavigationMutation: vi.fn(async () => {
        navigationStore.setState((state) => ({
          resources: new Map([...state.resources, [keyID(settled.key), settled]]),
        }));
      }),
    });
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for project/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive project" }));
    await act(async () => undefined);

    expect(port.calls).toContainEqual({ refs: [ref, "s1"], archived: true });
  });
  test("unarchiving a project clears confirmed sessions without clearing an individually archived sibling", async () => {
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    const first = "local:s1";
    const second = "local:s2";
    installState([
      catalogResource([{ key: "p", name: "Project", session_count: 2, is_archived: true }]),
      projectResource("p", [summary({ ref: first }), summary({ ref: second })]),
      locationResource(first, "p", "archived", true),
      locationResource(second, "p", "archived", true),
    ]);
    const settledFirst = locationResource(first, "p", "recent", false);
    const settledSecond = locationResource(second, "p", "archived", true);
    navigationStore.setState({
      applyNavigationMutation: vi.fn(async () => {
        navigationStore.setState((state) => ({
          resources: new Map([
            ...state.resources,
            [keyID(settledFirst.key), settledFirst],
            [keyID(settledSecond.key), settledSecond],
          ]),
        }));
      }),
    });
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for project/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Unarchive project" }));
    await act(async () => undefined);

    expect(port.calls).toContainEqual({ refs: [first, "s1"], archived: false });
    expect(port.calls).toContainEqual({ refs: [second, "s2"], archived: true });
    expect(port.calls.some((call) => call.refs.includes(second) && call.archived === false)).toBe(false);
  });
  test("a partial project archive leaves unconfirmed session cache flags alone", async () => {
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    const confirmed = "local:s1";
    const unconfirmed = "local:s2";
    installState([
      catalogResource([{ key: "p", name: "Merged", session_count: 2, sources: ["local", "host-a"] }]),
      projectResource("p", [summary({ ref: confirmed }), summary({ ref: unconfirmed })]),
    ]);
    const settled = locationResource(confirmed, "p", "archived", true);
    navigationStore.setState({
      applyNavigationMutation: vi.fn(async () => {
        // The answered owner's row settles archived; the failed owner's row has
        // no settled navigation answer at all.
        navigationStore.setState({ resources: new Map([[keyID(settled.key), settled]]) });
      }),
    });
    const client = new FakeClient();
    client.on("evener/archive/set", (params) => {
      if (params.source === "host-a") throw new Error("host-a archive store unreachable");
      return { ok: true, navigation: { generation_id: "g1", targets: [] } };
    });
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for merged/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Archive project" }));
    await act(async () => undefined);

    expect(port.calls).toEqual([{ refs: [confirmed, "s1"], archived: true }]);
  });
  test("deletes a controller-only project through the dialog with no source field", async () => {
    installState([
      catalogResource([{ key: "p", name: "Local", session_count: 1, sources: ["local"], working_dir: "/local/proj" }]),
    ]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    client.on("evener/project/delete", () => ({
      deleted: ["a"],
      skipped: [],
      navigation: { generation_id: "g1", targets: [] },
    }));
    connectionStore.getState().connect(client);
    render(<Rail />, client);

    fireEvent.click(screen.getByRole("button", { name: /actions for local/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete project…" }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    await act(async () => undefined);

    expect(client.calls).toContainEqual({
      method: "evener/project/delete",
      params: { key: "p", workingDir: "/local/proj" },
    });
  });

  test.each([
    ["session", "resolve"],
    ["session", "reject"],
    ["project", "resolve"],
    ["project", "reject"],
  ])("fences a deleted %s before held navigation can %s", { timeout: 3_000 }, async (kind, outcome) => {
    resetThreadsStoreForTests();
    const convergence = deferred<void>();
    const applyNavigationMutation = vi.fn(() => convergence.promise);
    const postMessage = vi.fn();
    setCacheChannelFactoryForTests(
      () => Object.assign(new EventTarget(), { postMessage, close() {} }) as unknown as BroadcastChannel,
    );
    installState(
      kind === "session"
        ? [sectionResource("live", [summary({ title: "Delete target", state: "ended", live: false })])]
        : [catalogResource([{ key: "p", name: "Delete target", session_count: 1, sources: ["local"] }])],
    );
    navigationStore.setState({ applyNavigationMutation });
    const response = {
      deleted: ["a", "local:a", "local:b"],
      skipped: [{ id: "c", reason: "busy" }],
      navigation: { generation_id: "g1", targets: [] },
    };
    const client = new FakeClient();
    client.on("evener/session/delete", () => response);
    client.on("evener/project/delete", () => response);
    connectionStore.getState().connect(client);
    render(<Rail />, client);
    try {
      fireEvent.click(screen.getByRole("button", { name: /actions for delete target/i }));
      fireEvent.click(screen.getByRole("menuitem", { name: kind === "session" ? "Delete…" : "Delete project…" }));
      fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
      await act(async () => undefined);
      expect(applyNavigationMutation).toHaveBeenCalledTimes(1);
      expect([...threadsStore.getState().deletedRefs]).toEqual(["local:a", "local:b"]);
      expect(postMessage).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({ kind: "deletion", refs: ["local:a", "local:b"] }),
      );
      // A new pane can try to hydrate while navigation is still held. The
      // shared action's response fence must stop it without a thread read.
      await act(async () => {
        await threadsStore.getState().ensureThread("local:b");
      });
      expect(threadsStore.getState().threads.has("local:b")).toBe(false);
      expect(client.calls.filter((call) => call.method === "thread/read")).toEqual([]);
      await act(async () => {
        if (outcome === "reject") convergence.reject(new Error("navigation unavailable"));
        else convergence.resolve();
      });
      expect([...threadsStore.getState().deletedRefs]).toEqual(["local:a", "local:b"]);
      expect(postMessage).toHaveBeenCalledTimes(1);
      if (outcome === "reject")
        expect(getToasts().some((toast) => toast.text.includes("navigation unavailable"))).toBe(true);
    } finally {
      await act(async () => {
        convergence.resolve();
      });
      resetThreadsStoreForTests();
    }
  });

  test("routes unpin and delete through rendered session dialogs and receipt convergence", async () => {
    const applyNavigationMutation = vi.fn().mockResolvedValue(undefined);
    const row = summary({ title: "Pinned delete", state: "ended", live: false });
    installState([
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "pins", name: "Pins", count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: [row], remaining: 0, truncated: false },
      ),
    ]);
    navigationStore.setState({ applyNavigationMutation });
    const client = new FakeClient();
    client.on("evener/session-pin/unpin", (params) => {
      expect(params).toEqual({ sessionRef: row.ref });
      return {
        ok: true,
        changed: true,
        assignment: { sessionRef: row.ref },
        navigation: { generation_id: "g1", targets: [] },
      };
    });
    client.on("evener/session/delete", () => ({
      deleted: ["a"],
      skipped: [],
      navigation: { generation_id: "g1", targets: [] },
    }));
    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for pinned delete/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Unpin" }));
    await act(async () => undefined);
    expect(client.calls).toContainEqual({ method: "evener/session-pin/unpin", params: { sessionRef: row.ref } });
    fireEvent.click(screen.getByRole("button", { name: /actions for pinned delete/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete…" }));
    fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await act(async () => undefined);
    expect(client.calls).toContainEqual({ method: "evener/session/delete", params: { ref: "local:a" } });
    expect(applyNavigationMutation).toHaveBeenCalledTimes(2);
  });

  test("a row that deletes its children sends the tree flag", async () => {
    const row = summary({ title: "ACP root", state: "ended", live: false, deletes_children: true });
    installState([sectionResource("live", [row])]);
    navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
    const client = new FakeClient();
    const params = vi.fn();
    client.on("evener/session/delete", (sent) => {
      params(sent);
      return {
        deleted: ["a"],
        skipped: [],
        navigation: { generation_id: "g1", targets: [] },
      };
    });
    connectionStore.getState().connect(client);
    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for acp root/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete…" }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(params).toHaveBeenCalledWith({ ref: "local:a", includeChildren: true }));
  });

  test("force stop is reachable after initial thread hydration fails and preserves success on refresh failure", async () => {
    resetThreadsStoreForTests();
    const client = new FakeClient("ready");
    connectionStore.getState().connect(client);
    const failedRead = deferred<void>();
    client.on("thread/read", () => {
      failedRead.resolve();
      throw new Error("daemon unavailable");
    });
    client.on("evener/thread/forceStop", () => ({}));
    const hydration = threadsStore.getState().ensureThread("local:a");
    await failedRead.promise;
    expect(threadsStore.getState().threads.has("local:a")).toBe(false);
    installState([
      catalogResource([{ key: "p", name: "Project", session_count: 1 }]),
      projectResource("p", [summary({ title: "Unresponsive", state: "unknown", live: false })]),
    ]);
    render(<Rail />, client);
    fireEvent.click(screen.getByText("Project"));
    fireEvent.click(screen.getByRole("button", { name: /actions for unresponsive/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Force shutdown…" }));
    expect(client.calls.filter((call) => call.method === "evener/thread/forceStop")).toHaveLength(0);
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(client.calls.filter((call) => call.method === "evener/thread/forceStop")).toEqual([
      { method: "evener/thread/forceStop", params: { ref: "local:a" } },
    ]);
    expect(getToasts().some((toast) => toast.text.includes("Session stopped"))).toBe(true);
    expect(client.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
    threadsStore.getState().releaseThread("local:a");
    await hydration;
    resetThreadsStoreForTests();
  });
  test("keeps AppWire shutdown pending through unrelated invalidation and until relevant target authority", async () => {
    const targetAuthority = deferred<void>();
    const targetRefreshStarted = deferred<void>();
    let projectReads = 0;
    const client = new FakeClient("ready");
    client.on("evener/navigation/read", async (params) => {
      if (params.resource === "manifest")
        return wireSnapshot(
          params,
          manifest({
            generation_id: "g1",
            sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
            catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
          }),
          '"manifest-1"',
          1,
          "g1",
        );
      if (params.resource === "catalog")
        return wireSnapshot(
          params,
          { projects: [{ key: "p", name: "Project", session_count: 1 }], remaining: 0 },
          '"catalog-1"',
          1,
          "g1",
        );
      if (params.resource === "project") {
        projectReads++;
        if (projectReads > 1) {
          targetRefreshStarted.resolve();
          await targetAuthority.promise;
          return wireSnapshot(
            params,
            {
              current: { sessions: [], remaining: 0 },
              recent: { sessions: [], remaining: 0 },
              archived: { sessions: [], remaining: 0 },
            },
            '"project-2"',
            2,
            "g1",
          );
        }
        return wireSnapshot(
          params,
          {
            current: { sessions: [summary({ title: "Shutdown me", project: "Project", live: true })], remaining: 0 },
            recent: { sessions: [], remaining: 0 },
            archived: { sessions: [], remaining: 0 },
          },
          '"project-1"',
          1,
          "g1",
        );
      }
      throw new Error(`unexpected navigation read ${JSON.stringify(params)}`);
    });
    client.on("thread/shutdown", () => ({}));
    connectionStore.setState({ state: "ready", serverInfo: undefined, client });
    navigationStore.init(client, { version: 1, generationId: "g1", sequence: 1, readVersions: [3] });
    await act(async () => {
      await navigationStore.getState().loadCatalog("projects");
      await navigationStore.getState().loadProject("p");
    });
    render(<Rail />, client);
    fireEvent.click(screen.getByText("Project"));
    fireEvent.click(screen.getByRole("button", { name: /actions for shutdown me/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Shut down" }));
    fireEvent.click(screen.getByRole("button", { name: "Shut down" }));
    await act(async () => undefined);
    expect(client.calls.filter((call) => call.method === "thread/shutdown")).toEqual([
      { method: "thread/shutdown", params: { ref: "local:a" } },
    ]);
    act(() =>
      client.emitNotification(
        navigationInvalidatedNotification({
          generationId: "g1",
          sequence: 2,
          targets: [{ kind: "pin_section", sectionId: "other", revision: 2 }],
        }),
      ),
    );
    await act(async () => undefined);
    expect(screen.getByText("Shut down this session?")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Shut down" }).hasAttribute("disabled")).toBe(true);
    expect(screen.getByRole("button", { name: /actions for shutdown me/i })).toBeTruthy();

    act(() =>
      client.emitNotification(
        navigationInvalidatedNotification({
          generationId: "g1",
          sequence: 3,
          targets: [{ kind: "project", projectKey: "p", revision: 2 }],
        }),
      ),
    );
    await act(async () => targetRefreshStarted.promise);
    expect(screen.getByText("Shut down this session?")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Shut down" }).hasAttribute("disabled")).toBe(true);
    expect(screen.getByRole("button", { name: /actions for shutdown me/i })).toBeTruthy();

    await act(async () => {
      targetAuthority.resolve(undefined);
      await targetAuthority.promise;
    });
    expect(screen.queryByText("Shut down this session?")).toBeNull();
    expect(screen.queryByRole("button", { name: /actions for shutdown me/i })).toBeNull();
    act(() => resetNavigationStoreForTests());
    client.close();
  });
  test("routes pin-section rename and delete dialogs through receipts and durable member count", async () => {
    const applyNavigationMutation = vi.fn().mockResolvedValue(undefined);
    installState([
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "pins", name: "Pins", count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: [summary({ title: "Pinned" })], remaining: 0, truncated: false },
      ),
    ]);
    const durableCatalog = resource(
      { kind: "pin_catalog", offset: 0, limit: 100 },
      { generation_id: "g1", revision: 2, pin_sections: [{ id: "pins", name: "Pins", count: 3 }], remaining: 0 },
    );
    const loadPinCatalogPages = vi.fn(async () => {
      navigationStore.setState((state) => {
        const resources = new Map(state.resources);
        resources.set(keyID(durableCatalog.key), durableCatalog);
        return { resources };
      });
    });
    navigationStore.setState({ applyNavigationMutation, loadPinCatalogPages });
    const client = new FakeClient();
    client.on("evener/pin-section/rename", (params) => {
      expect(params).toEqual({ sectionId: "pins", name: "Renamed" });
      return {
        ok: true,
        changed: true,
        section: { id: "pins", name: "Renamed", memberCount: 3 },
        navigation: { generation_id: "g1", targets: [] },
      };
    });
    client.on("evener/pin-section/delete", (params) => {
      expect(params).toEqual({ sectionId: "pins" });
      return {
        ok: true,
        changed: true,
        memberCount: 3,
        navigation: { generation_id: "g1", targets: [] },
      };
    });
    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for pins/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
    fireEvent.change(screen.getByLabelText("Section name"), { target: { value: "Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "Rename section" }));
    await act(async () => undefined);
    fireEvent.click(screen.getByRole("button", { name: /actions for pins/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete" }));
    await act(async () => undefined);
    expect(screen.getByText(/unpin 3 sessions/i)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Delete section" }));
    await act(async () => undefined);
    expect(loadPinCatalogPages).toHaveBeenCalledWith(true);
    expect(client.calls).toEqual([
      { method: "evener/pin-section/rename", params: { sectionId: "pins", name: "Renamed" } },
      { method: "evener/pin-section/delete", params: { sectionId: "pins" } },
    ]);
    expect(applyNavigationMutation).toHaveBeenCalledTimes(2);
  });
  test("refuses an empty pin-section name with an alert the name field describes", async () => {
    installState([
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "pins", name: "Pins", count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 },
        { generation_id: "g1", revision: 1, sessions: [summary({ title: "Pinned" })], remaining: 0, truncated: false },
      ),
    ]);
    const client = new FakeClient();
    render(<Rail />, client);
    fireEvent.click(screen.getByRole("button", { name: /actions for pins/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
    const input = screen.getByRole("textbox", { name: "Section name" });
    fireEvent.change(input, { target: { value: "   " } });
    fireEvent.click(screen.getByRole("button", { name: "Rename section" }));
    const alert = screen.getByRole("alert");
    expect(input.getAttribute("aria-describedby")).toBe(alert.id);
    expect(client.calls).toEqual([]);
    expect(screen.getByRole("textbox", { name: "Section name" })).toBe(input);
    expect((input as HTMLInputElement).value).toBe("   ");
    fireEvent.change(input, { target: { value: "Renamed" } });
    expect(screen.queryByRole("alert")).toBeNull();
    expect(input.hasAttribute("aria-describedby")).toBe(false);
  });
  test("shows a project root retry while retaining the summary row after a load error", async () => {
    const loadProject = vi.fn().mockRejectedValue(new Error("offline"));
    const catalog = catalogResource([{ key: "p", name: "Retry project", session_count: 1 }]);
    const before = adaptNavigationResources({
      ...navigationStore.getState(),
      resources: new Map([[keyID(catalog.key), catalog as ResourceState]]),
    }).projects[0];
    const rootError = { ...resource({ kind: "project", projectKey: "p" }, null), error: new Error("offline") };
    installState([catalog, rootError]);
    const after = adaptNavigationResources(navigationStore.getState()).projects[0];

    expect(before?.resourceError).toBeUndefined();
    expect(after).not.toBe(before);
    expect(after?.resourceError).toBe("offline");

    navigationStore.setState({ loadProject });
    render(<Rail />);
    expect(screen.getByText("Retry project")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledWith("p");
  });

  test("a resource with data and no graph renders no rows", () => {
    // The store attaches a graph to every resource it publishes with data, so
    // data alone is not a source of rows.
    const liveRows = sectionResource("live", [summary({ title: "Ungraphed live row" })]);
    const catalog = catalogResource([{ key: "p", name: "Ungraphed project", session_count: 1 }]);
    installState([
      { ...liveRows, normalized: undefined },
      { ...catalog, normalized: undefined },
    ]);
    render(<Rail />);
    expect(screen.queryByText("Ungraphed live row")).toBeNull();
    expect(screen.queryByText("Ungraphed project")).toBeNull();
  });

  test("an unrelated live session update does not reinvoke an unchanged errored project row", () => {
    const observer = vi.fn();
    const catalog = catalogResource([{ key: "p", name: "Retry project", session_count: 1 }]);
    const projectError = { ...resource({ kind: "project", projectKey: "p" }, null), error: new Error("offline") };
    installState([sectionResource("live", []), catalog, projectError]);
    render(
      <RailRenderObserver value={observer}>
        <Rail />
      </RailRenderObserver>,
    );
    expect(observer).toHaveBeenCalledWith("projectnode:p");
    observer.mockClear();

    const live = sectionResource("live", [summary({ ref: "local:sibling", title: "Sibling session" })]);
    act(() => {
      const resources = new Map(navigationStore.getState().resources);
      resources.set(keyID(live.key), live);
      navigationStore.setState({ resources });
    });

    // A graph-backed row is identified by its entity key, so the sibling is
    // found by what it shows rather than by a row id.
    expect(screen.getByText("Sibling session")).toBeTruthy();
    expect(observer).toHaveBeenCalled();
    expect(observer).not.toHaveBeenCalledWith("projectnode:p");
  });
});

// Legacy mode tests removed — legacy tree store retired per R50.

// The rail's organize-by host grouping: the whole feature gates on a settled
// manifest listing at least one non-local source (the spawn picker's own
// gate), the pref picks the shape, and Live groups under host subheaders
// whenever its rows span more than one host. Pinned sections and the
// archived tier keep the user's own arrangement whatever the mode.
describe("host grouping (organize by)", () => {
  const remoteManifest = (): NavigationManifest =>
    manifest({
      sources: [
        { id: "local", label: "this host", kind: "local", online: true },
        { id: "devbox", label: "devbox", kind: "appwire", online: true },
      ],
      sections: { live: { count: 2 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    });
  const hostGroupedResources = (): ResourceState[] => [
    sectionResource("live", [
      summary({ ref: "local:l1", title: "Local live run" }),
      summary({ ref: "devbox:d1", title: "Devbox live run", host_id: "devbox" }),
    ]),
    catalogResource([
      { key: "p", name: "Project", session_count: 1, sources: ["local", "devbox"], default_expanded: true },
    ]),
    projectResource("p", [
      summary({ ref: "local:p1", title: "Local project run" }),
      summary({ ref: "devbox:p1", title: "Devbox project run", host_id: "devbox" }),
    ]),
  ];

  beforeEach(() => {
    resetPrefsStoreForTests();
  });

  test("stays flat with no organize control while the manifest lists no remote source, whatever the pref says", () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState([
      sectionResource("live", [summary({ ref: "local:l1", title: "Local live run" })]),
      catalogResource([{ key: "p", name: "Project", session_count: 1 }]),
      projectResource("p", [summary({ ref: "local:p1", title: "Project run" })]),
    ]);
    render(<Rail />);
    expect(screen.queryByRole("button", { name: "Organize by" })).toBeNull();
    expect(screen.queryAllByTestId("rail-row-host-group")).toHaveLength(0);
    expect(screen.getByRole("heading", { name: "Projects" })).toBeTruthy();
    expect(screen.getByText("Local live run")).toBeTruthy();
  });

  // A flat row's launch must name this hub in the URL: the /new prefill
  // overwrites the spawn draft's source, so a draft left on a remote host
  // cannot survive the click and silently launch there.
  test("a flat project row names this hub on launch, not the draft's last choice", () => {
    installState([
      catalogResource([{ key: "p", name: "Project", session_count: 1, working_dir: "/repo/next" }]),
      projectResource("p", [summary({ ref: "local:p1", title: "Project run" })]),
    ]);
    render(<Rail />);
    fireEvent.click(screen.getByRole("button", { name: "New session in Project" }));
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Fnext&host=local");
    window.history.replaceState({}, "", "/");
  });

  test("a coalesced project's host copies launch with their own member working_dir", () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState(
      [
        catalogResource([
          {
            key: "p",
            name: "Project",
            session_count: 2,
            working_dir: "/repo/fallback",
            sources: ["local", "devbox"],
            members: [
              { key: "local-p", source: "local", working_dir: "/repo/local" },
              { key: "devbox-p", source: "devbox", working_dir: "/repo/devbox" },
            ],
          },
        ]),
        projectResource("p", [
          summary({ ref: "local:p1", title: "Local project run" }),
          summary({ ref: "devbox:p1", title: "Devbox project run", host_id: "devbox" }),
        ]),
      ],
      remoteManifest(),
    );
    render(<Rail />);
    const buttons = screen.getAllByRole("button", { name: "New session in Project" });
    expect(buttons).toHaveLength(2);
    fireEvent.click(buttons[1] as HTMLElement);
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Fdevbox&host=devbox");
    window.history.replaceState({}, "", "/");
    fireEvent.click(buttons[0] as HTMLElement);
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Flocal&host=local");
    window.history.replaceState({}, "", "/");
  });

  // Flat mode renders while the manifest has named no remote source, which
  // includes the first-load window where remote-owned projects are already
  // listed in the catalog: their launch must not fall back to this hub with
  // the remote working_dir.
  test("a flat row whose project lives on a host the manifest has not named offers no launch", () => {
    installState([
      catalogResource([
        { key: "r", name: "Remote-owned", session_count: 1, sources: ["devbox"], working_dir: "/repo/remote" },
      ]),
      projectResource("r", [summary({ ref: "devbox:r1", title: "Devbox run", host_id: "devbox" })]),
    ]);
    render(<Rail />);
    expect(screen.queryByRole("button", { name: "New session in Remote-owned" })).toBeNull();
  });

  test("offers the organize control once a remote source is listed; project-first keeps the Projects title and branches rows by host", () => {
    installState(hostGroupedResources(), remoteManifest());
    render(<Rail />);
    const organize = within(sectionRoot("Projects")).getByRole("button", { name: "Organize by" });
    expect(screen.getByRole("heading", { name: "Projects" }).parentElement?.contains(organize)).toBe(true);
    // Live groups by attention, never by host: the row away from this hub
    // names its host on its own line instead.
    const live = sectionRoot("Live");
    expect(within(live).queryAllByTestId("rail-row-host-group")).toHaveLength(0);
    expect(within(live).getAllByTestId("rail-row-band").length).toBeGreaterThan(0);
    const named = within(live).getAllByTestId("rail-row-why-host");
    expect(named).toHaveLength(1);
    expect(named[0]?.closest("[data-session-ref]")?.textContent).toContain("Devbox live run");
    // The default mode keeps the Projects title and its project rows; inside
    // a project a branch renders per host with loaded rows, and each starts
    // collapsed like any project branch.
    const projects = sectionRoot("Projects");
    expect(
      within(projects)
        .getAllByTestId("rail-row-host-group")
        .map((row) => row.textContent),
    ).toEqual(["this host", "devbox"]);
    expect(within(projects).queryByText("Devbox project run")).toBeNull();
    // The branch is a disclosure: activating it reveals the host's rows.
    fireEvent.click(within(projects).getByText("devbox"));
    expect(within(projects).getByText("Devbox project run")).toBeTruthy();
  });

  test("choosing Host, then project re-titles the section, regroups, and persists the choice", () => {
    installState(hostGroupedResources(), remoteManifest());
    render(<Rail />);
    fireEvent.click(screen.getByRole("button", { name: "Organize by" }));
    fireEvent.click(screen.getByRole("radio", { name: "Host, then project" }));
    expect(prefsStore.getState().sidebarGrouping).toBe("host-project");
    const hosts = sectionRoot("Hosts");
    expect(screen.getByRole("heading", { name: "Hosts" })).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Projects" })).toBeNull();
    expect(
      screen
        .getByRole("heading", { name: "Hosts" })
        .parentElement?.contains(within(hosts).getByRole("button", { name: "Organize by" })),
    ).toBe(true);
    // Hosts are the top groups now, in the same host order Live uses.
    expect(
      within(sectionRoot("Hosts"))
        .getAllByTestId("rail-row-host-group")
        .map((row) => row.textContent),
    ).toEqual(["this host", "devbox"]);
  });

  test("the organize popover offers a session-order toggle that reorders a project", () => {
    const oldCreated = summary({
      ref: "local:old",
      session_id: "old",
      title: "Old",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-11-01T00:00:00Z",
    });
    const newCreated = summary({
      ref: "local:new",
      session_id: "new",
      title: "New",
      created_at: "2026-06-01T00:00:00Z",
      updated_at: "2026-06-01T00:00:00Z",
    });
    installState(
      [
        sectionResource("live", []),
        catalogResource([
          { key: "p", name: "Project", session_count: 2, sources: ["local", "devbox"], default_expanded: true },
        ]),
        projectResource("p", [oldCreated, newCreated]),
      ],
      remoteManifest(),
    );
    render(<Rail />);
    const refs = () =>
      [...document.querySelectorAll<HTMLElement>("[data-session-ref]")].map((row) =>
        row.getAttribute("data-session-ref"),
      );
    expect(refs()).toEqual(["local:new", "local:old"]);
    fireEvent.click(screen.getByRole("button", { name: "Organize by" }));
    const groups = screen.getAllByRole("radiogroup");
    expect(groups).toHaveLength(2);
    const orderOptions = within(groups[1] as HTMLElement).getAllByRole("radio");
    expect(orderOptions[0]?.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(orderOptions[1] as HTMLElement);
    expect(prefsStore.getState().projectSessionOrder).toBe("lastActivity");
    expect(refs()).toEqual(["local:old", "local:new"]);
  });

  test("a single-host Live names no host, even in host-first mode", () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState([sectionResource("live", [summary({ ref: "local:l1", title: "Only local" })])], remoteManifest());
    render(<Rail />);
    expect(within(sectionRoot("Hosts")).getByRole("button", { name: "Organize by" })).toBeTruthy();
    expect(within(sectionRoot("Live")).queryAllByTestId("rail-row-host-group")).toHaveLength(0);
    expect(within(sectionRoot("Live")).queryAllByTestId("rail-row-why-host")).toHaveLength(0);
    expect(within(sectionRoot("Live")).getByText("Only local")).toBeTruthy();
  });

  test("keeps the organize control available when a remote source is listed but no sessions have loaded", () => {
    installState([], remoteManifest());
    render(<Rail />);
    expect(screen.getByText(/no sessions yet/i)).toBeTruthy();
    expect(within(sectionRoot("Projects")).getByRole("button", { name: "Organize by" })).toBeTruthy();
  });

  test("pinned and archived sections keep their own rows under host-first grouping", () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState(
      [
        sectionResource("live", [
          summary({ ref: "local:l1", title: "Local live run" }),
          summary({ ref: "devbox:d1", title: "Devbox live run", host_id: "devbox" }),
        ]),
        resource(
          { kind: "pin_catalog", offset: 0, limit: 100 },
          {
            generation_id: "g1",
            revision: 1,
            pin_sections: [{ id: "notes", name: "Research", count: 2 }],
            remaining: 0,
          },
        ),
        resource(
          { kind: "pin_section", sectionId: "notes", offset: 0, limit: 50 },
          {
            generation_id: "g1",
            revision: 1,
            sessions: [
              summary({ ref: "local:pinned", title: "Pinned local run" }),
              summary({ ref: "devbox:pinned", title: "Pinned remote run", host_id: "devbox" }),
            ],
            remaining: 0,
          },
        ),
        resource(
          { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
          {
            projects: [{ key: "old", name: "Old project", session_count: 1, sources: ["local", "devbox"] }],
            remaining: 0,
          },
        ),
        projectResource("old", [summary({ ref: "devbox:old1", title: "Archived remote run", host_id: "devbox" })]),
      ],
      remoteManifest(),
    );
    render(<Rail />);
    // Pinned rows stay flat: pinning is the user's own arrangement, and host
    // grouping never rewrites it.
    const pins = sectionRoot("Research");
    expect(within(pins).queryAllByTestId("rail-row-host-group")).toHaveLength(0);
    expect(within(pins).getByText("Pinned local run")).toBeTruthy();
    expect(within(pins).getByText("Pinned remote run")).toBeTruthy();
    // The archived tier keeps its project-group shape too. It starts
    // collapsed (the only section that does), so open it first.
    fireEvent.click(sectionDisclosure(/Archived sessions/));
    const archived = sectionRoot(/Archived sessions/);
    expect(within(archived).queryAllByTestId("rail-row-host-group")).toHaveLength(0);
    expect(within(archived).getByText("Old project")).toBeTruthy();
  });

  test("a reveal walks the host group and project copy its target row hides behind (host-first)", async () => {
    const restoreScroll = stubScrollIntoView();
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState(
      [
        catalogResource([{ key: "p", name: "Project", session_count: 1, sources: ["local", "devbox"] }]),
        projectResource("p", [summary({ ref: "devbox:target", title: "Target row", host_id: "devbox" })]),
      ],
      remoteManifest(),
    );
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="devbox:target" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(within(sectionRoot("Hosts")).getByText("Target row")).toBeTruthy();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      restoreScroll();
    }
  });

  // A retired test-run catalog's rows now render in the project tier, so the
  // reveal walks the same host group and copy an active project's row does.
  test("a reveal to a legacy test-run row expands its host group and copy (host-first)", async () => {
    const restoreScroll = stubScrollIntoView();
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState(
      [
        resource(
          { kind: "catalog", catalog: "test_runs", offset: 0, limit: 100 },
          {
            generation_id: "g1",
            revision: 1,
            projects: [{ key: "t", name: "Test run", session_count: 1, sources: ["local", "devbox"] }],
            remaining: 0,
          },
        ),
        projectResource("t", [summary({ ref: "devbox:target", title: "Target row", host_id: "devbox" })]),
      ],
      remoteManifest(),
    );
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="devbox:target" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      // Host grouping nests every project row under its host group; the
      // legacy row took the project tier, so it gets that shape too.
      expect(screen.getAllByTestId("rail-row-host-group").length).toBeGreaterThan(0);
      const row = document.querySelector('[data-session-ref="devbox:target"]');
      expect(row).toBeTruthy();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      restoreScroll();
    }
  });

  // The lazy-load effect must key on the ids the current grouping actually
  // renders: expanding a host-first copy fetches the project's rows, or the
  // copy sticks on its loading placeholder forever.
  test("expanding a host-first copy of an unloaded project loads its rows", async () => {
    const loadProject = vi.fn().mockResolvedValue(undefined);
    prefsStore.setState({ sidebarGrouping: "host-project" });
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ "projectnode:p@devbox": true }));
    installState(
      [catalogResource([{ key: "p", name: "Project", session_count: 1, sources: ["local", "devbox"] }])],
      remoteManifest(),
    );
    navigationStore.setState({ loadProject });
    try {
      render(<Rail />);
      await act(async () => undefined);
      expect(loadProject).toHaveBeenCalledWith("p");
    } finally {
      localStorage.removeItem(EXPANSION_STORAGE_KEY);
    }
  });

  test("collapsing one copy while a sibling stays expanded does not re-fire the project load", async () => {
    const loadProject = vi.fn(
      (_projectKey: string): Promise<ResourceState<NavigationProjectResource>> => new Promise(() => undefined),
    );
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState(
      [catalogResource([{ key: "p", name: "Project", session_count: 1, sources: ["local", "devbox"] }])],
      remoteManifest(),
    );
    navigationStore.setState({ loadProject });
    render(<Rail />);
    const copies = within(sectionRoot("Hosts")).getAllByText("Project");
    expect(copies).toHaveLength(2);
    const [first, second] = copies;
    if (!first || !second) throw new Error("expected both host copies to render");
    // Expand both copies: one load fires; the in-flight guard holds the second.
    fireEvent.click(first);
    await act(async () => undefined);
    fireEvent.click(second);
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledTimes(1);
    // Collapsing one copy while the other stays expanded must not clear the
    // project-wide guard and re-fire a duplicate concurrent load.
    fireEvent.click(first);
    await act(async () => undefined);
    expect(loadProject).toHaveBeenCalledTimes(1);
  });

  test("grouped Live rows show project context on the row and keep it in the hover card", () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState(
      [
        sectionResource("live", [
          summary({ ref: "local:l1", session_id: "l1", title: "Local live", project: "Evener", host_id: "local" }),
          summary({ ref: "devbox:l2", session_id: "l2", title: "Devbox live", project: "Radiant", host_id: "devbox" }),
        ]),
      ],
      remoteManifest(),
    );
    render(<Rail />);
    const live = sectionRoot("Live");
    // Live mixes projects, so its three-line rows name the project directly.
    expect(within(live).getByText("Evener")).toBeTruthy();
    expect(within(live).getByText("Radiant")).toBeTruthy();

    const panel = hoverForTooltip(within(live).getByText("Local live"));
    expect(within(panel).getByText("Evener")).toBeTruthy();
  });

  test("host grouping holds its shape across a manifest revalidation (last-known sources)", () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    installState([catalogResource([{ key: "p", name: "Project", session_count: 1 }])], remoteManifest());
    render(<Rail />);
    expect(screen.getByRole("heading", { name: "Hosts" })).toBeTruthy();
    // An invalidation that targets the manifest marks it stale; grouping is
    // a layout decision and must not blink to flat for the read's length.
    const settled = navigationStore.getState().manifest;
    if (!settled) throw new Error("no manifest installed");
    act(() => {
      navigationStore.setState({ manifest: { ...settled, stale: true } });
    });
    expect(screen.getByRole("heading", { name: "Hosts" })).toBeTruthy();
  });

  test("a host branch born mid-session opens itself instead of hiding the rows on screen", async () => {
    prefsStore.setState({ sidebarGrouping: "project-host" });
    localStorage.removeItem(EXPANSION_STORAGE_KEY);
    const local = summary({ ref: "local:l1", session_id: "l1", title: "Local row", host_id: "local", state: "active" });
    installState(
      [
        catalogResource([{ key: "p", name: "Project", session_count: 2, sources: ["local", "devbox"] }]),
        projectResource("p", [local], 1),
      ],
      remoteManifest(),
    );
    render(<Rail />);
    fireEvent.click(screen.getByText("Project"));
    await act(async () => undefined);
    const projects = sectionRoot("Projects");
    // The project's loaded rows sit on this hub alone, so they render flat.
    expect(within(projects).getByText("Local row")).toBeTruthy();
    // The reveal brings the second host's rows: the branches that appear
    // must open themselves - rows already on screen must not vanish
    // behind a collapsed branch.
    const loaded = projectResource("p", [
      local,
      summary({ ref: "devbox:d1", session_id: "d1", title: "Devbox row", host_id: "devbox", state: "active" }),
    ]);
    act(() => {
      navigationStore.setState((state) => ({
        resources: new Map([...state.resources, [keyID(loaded.key), loaded]]),
      }));
    });
    await act(async () => undefined);
    try {
      expect(within(projects).getByText("Local row")).toBeTruthy();
      expect(within(projects).getByText("Devbox row")).toBeTruthy();
    } finally {
      localStorage.removeItem(EXPANSION_STORAGE_KEY);
    }
  });

  test("a host-first copy that gains rows mid-session opens itself instead of hiding them", async () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    localStorage.removeItem(EXPANSION_STORAGE_KEY);
    const local = summary({ ref: "local:l1", session_id: "l1", title: "Local row", host_id: "local", state: "active" });
    installState(
      [
        catalogResource([{ key: "p", name: "Project", session_count: 2, sources: ["local", "devbox"] }]),
        projectResource("p", [local], 1),
      ],
      remoteManifest(),
    );
    render(<Rail />);
    const hosts = sectionRoot("Hosts");
    // Both hosts claim the project, but only this hub's rows are loaded:
    // its copy holds them while the devbox copy sits empty. Open the
    // loaded one, the same view the user would have on screen. Rail order
    // puts this hub's copy first, the same host order the section's group
    // rows pin.
    const localCopy = within(hosts).getAllByText("Project").at(0);
    if (!localCopy) throw new Error("no project copy rendered");
    fireEvent.click(localCopy);
    await act(async () => undefined);
    expect(within(hosts).getByText("Local row")).toBeTruthy();
    // The reveal brings the second host's rows: the copy that gains them
    // must open itself - the new rows must not hide behind a closed copy.
    const loaded = projectResource("p", [
      local,
      summary({ ref: "devbox:d1", session_id: "d1", title: "Devbox row", host_id: "devbox", state: "active" }),
    ]);
    act(() => {
      navigationStore.setState((state) => ({
        resources: new Map([...state.resources, [keyID(loaded.key), loaded]]),
      }));
    });
    await act(async () => undefined);
    try {
      expect(within(hosts).getByText("Local row")).toBeTruthy();
      expect(within(hosts).getByText("Devbox row")).toBeTruthy();
    } finally {
      localStorage.removeItem(EXPANSION_STORAGE_KEY);
    }
  });

  test("a fresh load's data is the at-rest shape: project-first branches stay collapsed", async () => {
    prefsStore.setState({ sidebarGrouping: "project-host" });
    localStorage.removeItem(EXPANSION_STORAGE_KEY);
    installState([], emptyManifest());
    render(<Rail />);
    await act(async () => undefined);
    // The rail mounts before navigation data lands - the store starts with
    // no manifest and no resources. The branches that arrive WITH the
    // catalog and rows are the at-rest shape, not mid-session births.
    act(() => {
      installState(
        [
          catalogResource([{ key: "p", name: "Project", session_count: 2, sources: ["local", "devbox"] }]),
          projectResource("p", [
            summary({ ref: "local:l1", session_id: "l1", title: "Local row", host_id: "local", state: "active" }),
            summary({ ref: "devbox:d1", session_id: "d1", title: "Devbox row", host_id: "devbox", state: "active" }),
          ]),
        ],
        remoteManifest(),
      );
    });
    await act(async () => undefined);
    try {
      // Open the project: whatever the birth effect wrote now shows. At
      // rest, both branches stay collapsed and their rows stay hidden.
      fireEvent.click(screen.getByText("Project"));
      await act(async () => undefined);
      expect(screen.queryByText("Local row")).toBeNull();
      expect(screen.queryByText("Devbox row")).toBeNull();
    } finally {
      localStorage.removeItem(EXPANSION_STORAGE_KEY);
    }
  });

  test("a fresh load's data is the at-rest shape: host-first copies stay collapsed", async () => {
    prefsStore.setState({ sidebarGrouping: "host-project" });
    localStorage.removeItem(EXPANSION_STORAGE_KEY);
    installState([], emptyManifest());
    render(<Rail />);
    await act(async () => undefined);
    act(() => {
      installState(
        [
          catalogResource([{ key: "p", name: "Project", session_count: 2, sources: ["local", "devbox"] }]),
          projectResource("p", [
            summary({ ref: "local:l1", session_id: "l1", title: "Local row", host_id: "local", state: "active" }),
            summary({ ref: "devbox:d1", session_id: "d1", title: "Devbox row", host_id: "devbox", state: "active" }),
          ]),
        ],
        remoteManifest(),
      );
    });
    await act(async () => undefined);
    try {
      const hosts = sectionRoot("Hosts");
      expect(within(hosts).queryByText("Local row")).toBeNull();
      expect(within(hosts).queryByText("Devbox row")).toBeNull();
    } finally {
      localStorage.removeItem(EXPANSION_STORAGE_KEY);
    }
  });

  test("a reveal of a subagent ref lands on its top-level carrier's row (host-first)", async () => {
    const restoreScroll = stubScrollIntoView();
    prefsStore.setState({ sidebarGrouping: "host-project" });
    const parent = summary({
      ref: "devbox:parent",
      session_id: "parent",
      title: "Parent run",
      host_id: "devbox",
    });
    installState(
      [
        catalogResource([
          { key: "p", name: "Project", session_count: 1, sources: ["local", "devbox"], default_expanded: true },
        ]),
        projectResource("p", [parent]),
        // The location lookup's answer for a nested ref: the rail renders no
        // row for it, so the reveal lands on the carrier top_level_ref names -
        // the one row the subagent's work is summarized on.
        resource(
          { kind: "location", ref: "devbox:child" },
          {
            generation_id: "g1",
            revision: 1,
            ref: "devbox:child",
            top_level_ref: "devbox:parent",
            top_level: false,
            tier: "current",
            project_key: "p",
            session: summary({
              ref: "devbox:child",
              session_id: "child",
              title: "Nested target",
              host_id: "devbox",
              kind: "subagent",
              state: "active",
            }),
          },
        ),
      ],
      remoteManifest(),
    );
    const consumed = vi.fn();
    try {
      render(<Rail revealTarget="devbox:child" onRevealConsumed={consumed} />);
      await act(async () => undefined);
      expect(within(sectionRoot("Hosts")).getByText("Parent run")).toBeTruthy();
      // No nested row renders for the subagent: the flat rail has no row for
      // the target itself, only its carrier.
      expect(within(sectionRoot("Hosts")).queryByText("Nested target")).toBeNull();
      expect(consumed).toHaveBeenCalledTimes(1);
    } finally {
      restoreScroll();
    }
  });
});

describe("the selected session's rail row", () => {
  test("the session the workspace shows is marked selected; its sibling is not", () => {
    installState([
      sectionResource("live", [
        summary({ ref: "local:a", session_id: "a", title: "Session Alpha" }),
        summary({ ref: "local:b", session_id: "b", title: "Session Beta" }),
      ]),
    ]);
    workspaceStore.setState({
      panes: [{ id: "pane_a", type: "session", params: { ref: "local:a" }, slot: "main" }],
      focusedPaneId: "pane_a",
    });
    render(<Rail />);

    const selected = screen.getByRole("treeitem", { name: /Session Alpha/i });
    const other = screen.getByRole("treeitem", { name: /Session Beta/i });
    expect(selected.getAttribute("aria-selected")).toBe("true");
    expect(other.getAttribute("aria-selected")).toBe("false");
  });

  test("no session row is selected while the workspace shows no session", () => {
    installState([sectionResource("live", [summary({ ref: "local:a", title: "Session Alpha" })])]);
    render(<Rail />);

    const row = screen.getByRole("treeitem", { name: /Session Alpha/i });
    expect(row.getAttribute("aria-selected")).toBe("false");
  });

  test("the highlight follows focus to another open session pane", () => {
    installState([
      sectionResource("live", [
        summary({ ref: "local:a", session_id: "a", title: "Session Alpha" }),
        summary({ ref: "local:b", session_id: "b", title: "Session Beta" }),
      ]),
    ]);
    workspaceStore.setState({
      panes: [
        { id: "pane_a", type: "session", params: { ref: "local:a" }, slot: "main" },
        { id: "pane_b", type: "session", params: { ref: "local:b" }, slot: "secondary" },
      ],
      focusedPaneId: "pane_a",
    });
    render(<Rail />);
    expect(screen.getByRole("treeitem", { name: /Session Alpha/i }).getAttribute("aria-selected")).toBe("true");

    act(() => workspaceStore.getState().focusPane("pane_b"));

    expect(screen.getByRole("treeitem", { name: /Session Alpha/i }).getAttribute("aria-selected")).toBe("false");
    expect(screen.getByRole("treeitem", { name: /Session Beta/i }).getAttribute("aria-selected")).toBe("true");
  });

  test("a project row carries no aria-selected state at all", () => {
    installState([
      sectionResource("live", [summary({ ref: "local:a", title: "Session Alpha" })]),
      catalogResource([{ key: "p", name: "Zeta project", session_count: 1 }]),
      projectResource("p", [summary({ ref: "local:a", title: "Session Alpha" })]),
    ]);
    render(<Rail />);

    expect(screen.getByRole("treeitem", { name: /Zeta project/i }).hasAttribute("aria-selected")).toBe(false);
  });

  test("a session listed in two sections is selected once in each section's own tree", () => {
    installState([
      sectionResource("live", [summary({ ref: "local:a", title: "Session Alpha" })]),
      resource(
        { kind: "pin_catalog", offset: 0, limit: 100 },
        { generation_id: "g1", revision: 1, pin_sections: [{ id: "pins", name: "Pins", count: 1 }], remaining: 0 },
      ),
      resource(
        { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 },
        {
          generation_id: "g1",
          revision: 1,
          sessions: [summary({ ref: "local:a", title: "Session Alpha" })],
          remaining: 0,
        },
      ),
    ]);
    workspaceStore.setState({
      panes: [{ id: "p", type: "session", params: { ref: "local:a" }, slot: "main" }],
      focusedPaneId: "p",
    });
    render(<Rail />);

    // Each rail section renders its OWN role=tree, so the same session appearing
    // in Live and in a pin section is one selected row in each tree - never two
    // selected rows inside one tree, which is the invariant single-select ARIA
    // actually constrains.
    const trees = screen.getAllByRole("tree");
    expect(trees).toHaveLength(2);
    for (const tree of trees) {
      expect(within(tree).queryAllByRole("treeitem", { selected: true })).toHaveLength(1);
    }
  });
});

describe("archived rows come from evener/archived/list", () => {
  const archivedRow = (index: number) =>
    summary({ ref: `local:old-${index}`, session_id: `old-${index}`, title: `Old run ${index}`, live: false });
  const archivedCatalog = (moreArchived: number) =>
    resource(
      { kind: "catalog", catalog: "projects", offset: 0, limit: 100 },
      {
        generation_id: "g1",
        revision: 1,
        projects: [{ key: "p", name: "Proj", session_count: moreArchived + 1, more_archived: moreArchived }],
        remaining: 0,
      },
    );
  function installList(rows: NavigationSessionSummary[], total: number, nextCursor?: string) {
    archivedListStore.setState({
      lists: {
        [archivedListKey("projects", "p")]: { rows, total, nextCursor, loaded: true, loading: false, error: null },
      },
    });
  }

  beforeEach(() => resetArchivedListStoreForTests());

  test("the summary path takes archived rows from the list and counts the rest as not yet loaded", () => {
    installState([archivedCatalog(60), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    const rows = Array.from({ length: 50 }, (_, i) => archivedRow(i));
    installList(rows, 60, "cursor-1");
    const adapted = adaptNavigationResources(navigationStore.getState(), archivedListStore.getState().lists);
    const project = adapted.projects.find((candidate) => candidate.key === "p");
    const archived = project?.sessions.filter((session) => session.tier === "archived") ?? [];
    expect(archived.map((session) => session.ref)).toEqual(rows.map((row) => row.ref));
    expect(archived[0]?.project_key).toBe("p");
    expect(project?.more_archived).toBe(10);
  });

  test("once the list loads, its own total counts the rows not yet loaded", () => {
    installState([archivedCatalog(60), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    installList(
      Array.from({ length: 50 }, (_, i) => archivedRow(i)),
      61,
      "cursor-1",
    );
    const adapted = adaptNavigationResources(navigationStore.getState(), archivedListStore.getState().lists);
    expect(adapted.projects.find((candidate) => candidate.key === "p")?.more_archived).toBe(11);
  });

  test("before the list loads, the whole archived count is not yet loaded", () => {
    installState([archivedCatalog(60), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    const adapted = adaptNavigationResources(navigationStore.getState(), archivedListStore.getState().lists);
    const project = adapted.projects.find((candidate) => candidate.key === "p");
    expect(project?.sessions.some((session) => session.tier === "archived")).toBe(false);
    expect(project?.more_archived).toBe(60);
  });

  test("the graph path ignores the navigation archived tier and reads the list", () => {
    const catalogKey = { kind: "catalog", catalog: "projects", offset: 0, limit: 100 } as const;
    const projectSummary = { key: "p", name: "Proj", session_count: 61, more_archived: 60 };
    const projectSummaryKey = scopedEntityKey(catalogKey, "1");
    const catalog = normalizedResource(
      catalogKey,
      { projects: [projectSummary] },
      {
        metadata: {},
        entities: [{ key: projectSummaryKey, kind: "project", value: projectSummary }],
        containers: [
          {
            key: navigationRootContainerKey(catalogKey, "projects"),
            owner: { kind: "resource_root", slot: "projects" },
            children: [projectSummaryKey],
          },
        ],
      },
    );
    installState([catalog, graphProjectResource("p", "3", "4", summary({ ref: "local:now", title: "Now" }))]);
    installList([archivedRow(0), archivedRow(1)], 60, "cursor-1");
    const adapted = adaptNavigationResources(navigationStore.getState(), archivedListStore.getState().lists);
    const project = adapted.projects.find((candidate) => candidate.key === "p");
    expect(project?.sessions.filter((session) => session.tier === "archived").map((session) => session.ref)).toEqual([
      "local:old-0",
      "local:old-1",
    ]);
    expect(project?.more_archived).toBe(58);
  });

  test("the Archived sessions count is the project's archived total, not its loaded rows", () => {
    installState([archivedCatalog(60), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    installList(
      Array.from({ length: 50 }, (_, i) => archivedRow(i)),
      60,
      "cursor-1",
    );
    render(<Rail />);
    expect(screen.getByRole("heading", { name: /Archived sessions \(60\)/ })).toBeTruthy();
  });

  test("a hydrated project with archived sessions fetches its archived list", async () => {
    const client = new FakeClient("ready");
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(0)], total: 1 };
    });
    connectionStore.getState().connect(client);
    installState([archivedCatalog(1), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    render(<Rail />, client);
    await waitFor(() => expect(seen).toEqual([{ catalog: "projects", projectKey: "p" }]));
  });

  test("a reveal of an archived session on a later page pages the list until its row renders", async () => {
    const restoreScroll = stubScrollIntoView();
    const client = new FakeClient("ready");
    const cursors: Array<string | undefined> = [];
    client.on("evener/archived/list", (params) => {
      cursors.push(params.cursor);
      return params.cursor === "cursor-1"
        ? { sessions: [archivedRow(1)], total: 2, nextCursor: "cursor-2" }
        : { sessions: [archivedRow(2)], total: 2 };
    });
    connectionStore.getState().connect(client);
    installState([
      archivedCatalog(3),
      projectResource("p", [summary({ ref: "local:now", title: "Now" })]),
      resource(
        { kind: "location", ref: "local:old-2" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:old-2",
          top_level_ref: "local:old-2",
          top_level: true,
          tier: "archived",
          project_key: "p",
          session: archivedRow(2),
        },
      ),
    ]);
    installList([archivedRow(0)], 3, "cursor-1");
    const consumed = vi.fn();
    render(<Rail revealTarget="local:old-2" onRevealConsumed={consumed} />, client);
    await waitFor(() => expect(cursors).toEqual(["cursor-1", "cursor-2"]));
    await waitFor(() => expect(document.querySelector('[data-session-ref="local:old-2"]')).not.toBeNull());
    // The reveal scrolls in a passive effect that can lag the row's render;
    // the stub cannot be restored until that effect has consumed the reveal.
    await act(async () => undefined);
    expect(consumed).toHaveBeenCalledTimes(1);
    restoreScroll();
  });

  test("a reveal of an archived session fetches the first page when navigation counts none", async () => {
    const restoreScroll = stubScrollIntoView();
    const client = new FakeClient("ready");
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(0)], total: 1 };
    });
    connectionStore.getState().connect(client);
    installState([
      archivedCatalog(0),
      projectResource("p", [summary({ ref: "local:now", title: "Now" })]),
      resource(
        { kind: "location", ref: "local:old-0" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:old-0",
          top_level_ref: "local:old-0",
          top_level: true,
          tier: "archived",
          project_key: "p",
          session: archivedRow(0),
        },
      ),
    ]);
    const consumed = vi.fn();
    render(<Rail revealTarget="local:old-0" onRevealConsumed={consumed} />, client);
    await waitFor(() => expect(document.querySelector('[data-session-ref="local:old-0"]')).not.toBeNull());
    expect(seen).toEqual([{ catalog: "projects", projectKey: "p" }]);
    // The reveal scrolls in a passive effect that can lag the row's render;
    // the stub cannot be restored until that effect has consumed the reveal.
    await act(async () => undefined);
    expect(consumed).toHaveBeenCalledTimes(1);
    restoreScroll();
  });

  // A counted project whose archived session is the reveal target. Folds start
  // open, so the reveal reaches the list on the count effect's own commit
  // rather than a re-run after it.
  function installRevealIntoCountedProject() {
    localStorage.setItem(
      EXPANSION_STORAGE_KEY,
      JSON.stringify({ "projectnode:p": true, "section:archived": true, "archivedgroup:p": true }),
    );
    installState([
      archivedCatalog(1),
      projectResource("p", [summary({ ref: "local:now", title: "Now" })]),
      resource(
        { kind: "location", ref: "local:old-0" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:old-0",
          top_level_ref: "local:old-0",
          top_level: true,
          tier: "archived",
          project_key: "p",
          session: archivedRow(0),
        },
      ),
    ]);
  }

  test("a reveal of an archived session in a counted project fetches its list once", async () => {
    const restoreScroll = stubScrollIntoView();
    const client = new FakeClient("ready");
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(0)], total: 1 };
    });
    connectionStore.getState().connect(client);
    installRevealIntoCountedProject();
    render(<Rail revealTarget="local:old-0" />, client);
    await waitFor(() => expect(document.querySelector('[data-session-ref="local:old-0"]')).not.toBeNull());
    await act(async () => undefined);
    expect(seen).toEqual([{ catalog: "projects", projectKey: "p" }]);
    restoreScroll();
  });

  test("a reveal retries a failed first archived-list fetch and renders the row", async () => {
    const restoreScroll = stubScrollIntoView();
    const client = new FakeClient("ready");
    let requests = 0;
    client.on("evener/archived/list", () => {
      requests += 1;
      if (requests === 1) throw new Error("hub busy");
      return { sessions: [archivedRow(0)], total: 1 };
    });
    connectionStore.getState().connect(client);
    installRevealIntoCountedProject();
    render(<Rail revealTarget="local:old-0" />, client);
    await waitFor(() => expect(document.querySelector('[data-session-ref="local:old-0"]')).not.toBeNull());
    await act(async () => undefined);
    expect(requests).toBe(2);
    restoreScroll();
  });

  test("a hub that keeps failing the archived list is asked once more per reveal", async () => {
    const restoreScroll = stubScrollIntoView();
    const client = new FakeClient("ready");
    let requests = 0;
    client.on("evener/archived/list", () => {
      requests += 1;
      throw new Error("hub down");
    });
    connectionStore.getState().connect(client);
    installRevealIntoCountedProject();
    render(<Rail revealTarget="local:old-0" />, client);
    await waitFor(() => expect(requests).toBe(2));
    await act(async () => undefined);
    await act(async () => undefined);
    expect(requests).toBe(2);
    expect(archivedListStore.getState().lists[archivedListKey("projects", "p")]?.error).toBe(
      friendlyErrorMessage(new Error("hub down")),
    );
    restoreScroll();
  });

  test("an archived continuation discloses only fork originals and preserves their action refs", () => {
    const original = summary({ ref: "local:orig", session_id: "orig", title: "Original", kind: "fork", live: false });
    const delegate = summary({
      ref: "local:delegate",
      session_id: "delegate",
      title: "Delegate",
      kind: "subagent",
      live: false,
    });
    localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ "section:archived": true, "archivedgroup:p": true }));
    installState([archivedCatalog(1), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    installList([{ ...archivedRow(0), children: [original, delegate] }], 1);
    render(<Rail />);
    const continuation = screen.getByRole("treeitem", { name: /Old run 0/i });
    expect(continuation.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByText("Original")).toBeNull();
    fireEvent.click(within(continuation).getByTestId("rail-chevron"));
    expect(continuation.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByText("Original")).toBeTruthy();
    expect(screen.queryByText("Delegate")).toBeNull();
    fireEvent.click(screen.getByText("Original"));
    expect(window.location.pathname).toBe("/s/local%3Aorig");
    fireEvent.click(within(continuation).getByTestId("rail-chevron"));
    expect(screen.queryByText("Original")).toBeNull();
    window.history.replaceState({}, "", "/");
  });

  test("a whole archived project's original reveals through the continuation disclosure", async () => {
    const restoreScroll = stubScrollIntoView();
    const original = summary({ ref: "local:orig", session_id: "orig", title: "Original", kind: "fork", live: false });
    const continuation = { ...archivedRow(0), children: [original] };
    installState([
      resource(
        { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
        {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "p", name: "Proj", session_count: 1, more_archived: 1 }],
          remaining: 0,
        },
      ),
      projectResource("p", []),
      resource(
        { kind: "location", ref: "local:orig" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:orig",
          top_level_ref: "local:old-0",
          top_level: false,
          tier: "archived",
          project_key: "p",
          session: original,
        },
      ),
    ]);
    archivedListStore.setState({
      lists: {
        [archivedListKey("archived_projects", "p")]: {
          rows: [continuation],
          total: 1,
          loaded: true,
          loading: false,
          error: null,
        },
      },
    });
    const consumed = vi.fn();
    render(<Rail revealTarget="local:orig" onRevealConsumed={consumed} />);
    await waitFor(() => expect(document.querySelector('[data-session-ref="local:orig"]')).not.toBeNull());
    await act(async () => undefined);
    expect(consumed).toHaveBeenCalledTimes(1);
    restoreScroll();
  });

  test("a reveal of a fork original under an archived row pages until its continuation loads", async () => {
    const restoreScroll = stubScrollIntoView();
    const client = new FakeClient("ready");
    const cursors: Array<string | undefined> = [];
    const original = summary({ ref: "local:orig", session_id: "orig", title: "Original", kind: "fork", live: false });
    client.on("evener/archived/list", (params) => {
      cursors.push(params.cursor);
      return { sessions: [{ ...archivedRow(2), children: [original] }], total: 3, nextCursor: "cursor-2" };
    });
    connectionStore.getState().connect(client);
    installState([
      archivedCatalog(2),
      projectResource("p", [summary({ ref: "local:now", title: "Now" })]),
      resource(
        { kind: "location", ref: "local:orig" },
        {
          generation_id: "g1",
          revision: 1,
          ref: "local:orig",
          top_level_ref: "local:old-2",
          top_level: false,
          tier: "archived",
          project_key: "p",
          session: original,
        },
      ),
    ]);
    installList([archivedRow(0)], 2, "cursor-1");
    const consumed = vi.fn();
    render(<Rail revealTarget="local:orig" onRevealConsumed={consumed} />, client);
    await waitFor(() => expect(document.querySelector('[data-session-ref="local:orig"]')).not.toBeNull());
    await act(async () => undefined);
    expect(cursors).toEqual(["cursor-1"]);
    expect(consumed).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByText("Original"));
    expect(window.location.pathname).toBe("/s/local%3Aorig");
    window.history.replaceState({}, "", "/");
    restoreScroll();
  });

  test("a loaded list refetches when the navigation count moves past it", async () => {
    const client = new FakeClient("ready");
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(0), archivedRow(1), archivedRow(2)], total: 3 };
    });
    connectionStore.getState().connect(client);
    installState([archivedCatalog(3), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    installList([archivedRow(0), archivedRow(1)], 2);
    render(<Rail />, client);
    await waitFor(() => expect(seen).toEqual([{ catalog: "projects", projectKey: "p" }]));
    await act(async () => undefined);
    expect(seen).toHaveLength(1);
  });

  test("unarchiving an unpinned session beyond the loaded Recent page clears the cached archive flag", async () => {
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    setOutlineArchivedReader((r) =>
      selectSessionArchived(r, navigationStore.getState(), archivedListStore.getState().lists),
    );
    const ref = "local:deep_unarchived";
    const settled = locationResource(ref, "p", "recent", false);
    const client = new FakeClient("ready");
    // The real store's one-shot location read gives up its only owner as soon as
    // it resolves; this test proves the rail keeps the answer long enough to
    // reconcile the transcript cache and then drops the resource again.
    client.on("evener/navigation/read", (params) => {
      if (params.resource === "location" && params.ref === ref) {
        return wireSnapshot(params, settled.data, '"settled"', 2, "g1");
      }
      return wireSnapshot(params, emptyManifest(), '"empty"', 1, "g1");
    });
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);
    const dispose = initNavigation(client, capability("g1"));
    try {
      // Let boot settle its own manifest read before seeding: the seeded
      // resources are what the rail renders, and a late boot write must not
      // replace them mid-test.
      await waitFor(() => expect(navigationStore.getState().manifest?.data ?? null).not.toBeNull());
      const lookupLocation = navigationStore.getState().lookupLocation;
      installState([archivedCatalog(1), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
      navigationStore.setState({ lookupLocation });
      installList([summary({ ref, session_id: "deep_unarchived", title: "Deep Run", archived: true })], 1);
      render(<Rail />, client);
      const baseline = navigationStore.getState().visibleResourceKeys;

      const archived = sectionRoot(/Archived sessions/);
      fireEvent.click(within(archived).getByRole("button", { name: /Archived sessions/ }));
      fireEvent.click(within(archived).getByText("Proj"));
      fireEvent.click(screen.getByRole("button", { name: /actions for deep run/i }));
      fireEvent.click(screen.getByRole("menuitem", { name: "Unarchive" }));

      await waitFor(() => expect(port.calls).toContainEqual({ refs: [ref, "deep_unarchived"], archived: false }));
      expect(navigationStore.getState().visibleResourceKeys).toEqual(baseline);
      expect(navigationStore.getState().resources.has(keyID({ kind: "location", ref }))).toBe(false);
    } finally {
      act(dispose);
    }
  });

  test("a list whose total still disagrees with the navigation count is not refetched again", async () => {
    const client = new FakeClient("ready");
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(0), archivedRow(1)], total: 2 };
    });
    connectionStore.getState().connect(client);
    installState([archivedCatalog(3), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    installList([archivedRow(0), archivedRow(1)], 2);
    render(<Rail />, client);
    await waitFor(() => expect(seen).toHaveLength(1));
    for (let turn = 0; turn < 5; turn++) await act(async () => undefined);
    expect(seen).toHaveLength(1);
  });

  test("a list an action already refreshed is not refetched when the navigation count catches up", async () => {
    const client = new FakeClient("ready");
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(0), archivedRow(1), archivedRow(2)], total: 3 };
    });
    connectionStore.getState().connect(client);
    const project = projectResource("p", [summary({ ref: "local:now", title: "Now" })]);
    installState([archivedCatalog(2), project]);
    installList([archivedRow(0), archivedRow(1)], 2);
    render(<Rail />, client);
    await act(async () => {
      await refreshLoadedArchivedLists();
    });
    expect(seen).toHaveLength(1);
    act(() => installState([archivedCatalog(3), project]));
    for (let turn = 0; turn < 5; turn++) await act(async () => undefined);
    expect(seen).toHaveLength(1);
  });

  test("a project counts the navigation's archived total while its first page loads", () => {
    installState([archivedCatalog(3), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    archivedListStore.setState({
      lists: {
        [archivedListKey("projects", "p")]: { rows: [], total: 0, loaded: false, loading: true, error: null },
      },
    });
    const adapted = adaptNavigationResources(navigationStore.getState(), archivedListStore.getState().lists);
    expect(adapted.projects.find((candidate) => candidate.key === "p")?.more_archived).toBe(3);
  });

  test("a count that moves while the list loads refetches once the stale answer lands", async () => {
    const client = new FakeClient("ready");
    const stale = { sessions: [archivedRow(0), archivedRow(1)], total: 2 };
    const fresh = { sessions: [archivedRow(0), archivedRow(1), archivedRow(2)], total: 3 };
    let release: () => void = () => undefined;
    const seen: unknown[] = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      if (seen.length > 1) return fresh;
      return new Promise((resolve) => {
        release = () => resolve(stale);
      });
    });
    connectionStore.getState().connect(client);
    const project = projectResource("p", [summary({ ref: "local:now", title: "Now" })]);
    installState([archivedCatalog(2), project]);
    installList([archivedRow(0), archivedRow(1)], 2);
    render(<Rail />, client);
    let refreshing: Promise<void> = Promise.resolve();
    act(() => {
      refreshing = refreshLoadedArchivedLists();
    });
    await waitFor(() => expect(seen).toHaveLength(1));
    act(() => installState([archivedCatalog(3), project]));
    await act(async () => {
      release();
      await refreshing;
    });
    await waitFor(() => expect(seen).toHaveLength(2));
  });

  describe("a change inside an archived session, which leaves the count as it was", () => {
    const changed = (projectKey: string, sequence: number) =>
      navigationInvalidatedNotification({
        generationId: "g1",
        sequence,
        targets: [{ kind: "project", projectKey, revision: sequence }],
      });

    const quiet = async () => {
      for (let turn = 0; turn < 5; turn++) await act(async () => undefined);
    };

    // A hub holding one archived row whose title and revision a test moves.
    // Each read waits for answer(), and answers with the row as it is then.
    function openArchive() {
      const client = new FakeClient("ready");
      const hub = { title: "First title", revision: "r1" };
      const reads: ArchivedListParams[] = [];
      const waiting: Array<() => void> = [];
      client.on("evener/archived/list", (params) => {
        reads.push(params);
        return new Promise((resolve) => {
          waiting.push(() =>
            resolve(
              params.revision === hub.revision
                ? { sessions: [], total: 1, revision: hub.revision, unchanged: true }
                : { sessions: [{ ...archivedRow(0), title: hub.title }], total: 1, revision: hub.revision },
            ),
          );
        });
      });
      const answer = async () => {
        await waitFor(() => expect(waiting).not.toHaveLength(0));
        await act(async () => {
          for (const land of waiting.splice(0)) land();
        });
      };
      connectionStore.getState().connect(client);
      installState([archivedCatalog(1), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
      navigationStore.setState({
        expanded: new Map([
          ["section:archived", true],
          ["projectnode:p", true],
          ["archivedgroup:p", true],
        ]),
      });
      const shown = () => document.querySelector('[data-session-ref="local:old-0"]')?.textContent ?? "";
      return { client, hub, reads, answer, shown };
    }

    test("reaches the row, which stays shown while its list is read again", async () => {
      const { client, hub, reads, answer, shown } = openArchive();
      render(<Rail />, client);
      await answer();
      expect(shown()).toContain("First title");

      Object.assign(hub, { title: "Second title", revision: "r2" });
      act(() => client.emitNotification(changed("p", 1)));
      await waitFor(() => expect(reads).toHaveLength(2));
      expect(reads[1]).toEqual({ catalog: "projects", projectKey: "p", revision: "r1" });
      expect(shown()).toContain("First title");
      await answer();
      expect(shown()).toContain("Second title");
    });

    test("costs one read for a burst and one more for what arrives during it, and then none", async () => {
      const { client, hub, reads, answer, shown } = openArchive();
      render(<Rail />, client);
      await answer();

      act(() => {
        for (const sequence of [1, 2, 3]) client.emitNotification(changed("p", sequence));
      });
      await waitFor(() => expect(reads).toHaveLength(2));
      act(() => client.emitNotification(changed("p", 4)));
      act(() => client.emitNotification(changed("p", 5)));
      await quiet();
      expect(reads).toHaveLength(2);
      await answer();
      await waitFor(() => expect(reads).toHaveLength(3));
      Object.assign(hub, { title: "Second title", revision: "r2" });
      await answer();
      expect(shown()).toContain("Second title");
      await quiet();
      expect(reads).toHaveLength(3);
    });

    test("in another project reads nothing", async () => {
      const { client, reads, answer } = openArchive();
      render(<Rail />, client);
      await answer();
      act(() => client.emitNotification(changed("elsewhere", 1)));
      await quiet();
      expect(reads).toHaveLength(1);
    });

    test("while no rail shows the list is read when one does", async () => {
      const { client, hub, reads, answer, shown } = openArchive();
      const { unmount } = render(<Rail />, client);
      await answer();
      unmount();
      Object.assign(hub, { title: "Second title", revision: "r2" });
      act(() => client.emitNotification(changed("p", 1)));
      await quiet();
      expect(reads).toHaveLength(1);
      render(<Rail />, client);
      await answer();
      expect(reads).toHaveLength(2);
      expect(shown()).toContain("Second title");
    });

    test("missed while the connection was away is read once it recovers", async () => {
      const { client, hub, answer, shown } = openArchive();
      render(<Rail />, client);
      await answer();
      Object.assign(hub, { title: "Second title", revision: "r2" });
      act(() => client.emitStateChange("reconnecting"));
      act(() => client.emitStateChange("ready"));
      await answer();
      expect(shown()).toContain("Second title");
    });
  });

  test("a session in both navigation and the archived list renders once", () => {
    installState([archivedCatalog(1), projectResource("p", [summary({ ref: "local:old-0", title: "Old run 0" })])]);
    installList([archivedRow(0)], 1);
    const adapted = adaptNavigationResources(navigationStore.getState(), archivedListStore.getState().lists);
    const project = adapted.projects.find((candidate) => candidate.key === "p");
    expect(project?.sessions.filter((session) => session.ref === "local:old-0")).toHaveLength(1);
  });

  test("the archived fold's overflow row loads the list's next page", async () => {
    const client = new FakeClient("ready");
    const seen: Array<{ cursor?: string }> = [];
    client.on("evener/archived/list", (params) => {
      seen.push(params);
      return { sessions: [archivedRow(2)], total: 3 };
    });
    connectionStore.getState().connect(client);
    installState([archivedCatalog(3), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
    installList([archivedRow(0), archivedRow(1)], 3, "cursor-1");
    render(<Rail />, client);
    fireEvent.click(sectionDisclosure(/Archived sessions/));
    const archived = sectionRoot(/Archived sessions/);
    fireEvent.click(within(archived).getByText("Proj"));
    fireEvent.click(within(archived).getByText(/1 older/));
    await waitFor(() => expect(seen.some((params) => params.cursor === "cursor-1")).toBe(true));
    await waitFor(() => expect(within(archived).getByText("Old run 2")).toBeTruthy());
  });

  class RailBoundaryObserver {
    static observers: RailBoundaryObserver[] = [];
    target: Element | null = null;
    disconnected = false;
    constructor(
      private readonly callback: IntersectionObserverCallback,
      readonly options?: IntersectionObserverInit,
    ) {
      RailBoundaryObserver.observers.push(this);
    }
    observe(target: Element): void {
      this.target = target;
    }
    disconnect(): void {
      this.disconnected = true;
    }
    emit(visible: boolean): void {
      if (this.disconnected) return;
      this.callback(
        [{ isIntersecting: visible } as IntersectionObserverEntry],
        this as unknown as IntersectionObserver,
      );
    }
  }

  test("an archived overflow row auto-loads its next pages as it scrolls into view", async () => {
    vi.stubGlobal("IntersectionObserver", RailBoundaryObserver);
    try {
      const client = new FakeClient("ready");
      const cursors: Array<string | undefined> = [];
      client.on("evener/archived/list", (params) => {
        cursors.push(params.cursor);
        if (params.cursor === "cursor-1") return { sessions: [archivedRow(2)], total: 4, nextCursor: "cursor-2" };
        return { sessions: [archivedRow(3)], total: 4 };
      });
      connectionStore.getState().connect(client);
      installState([archivedCatalog(4), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
      installList([archivedRow(0), archivedRow(1)], 4, "cursor-1");
      render(<Rail />, client);

      fireEvent.click(sectionDisclosure(/Archived sessions/));
      const archived = sectionRoot(/Archived sessions/);
      fireEvent.click(within(archived).getByText("Proj"));
      expect(within(archived).getByTestId("rail-row-overflow")).toBeTruthy();

      const firstObserver = RailBoundaryObserver.observers.at(-1);
      expect(firstObserver?.options?.rootMargin).toBe("200px");
      await act(async () => {
        firstObserver?.emit(true);
      });
      await waitFor(() => expect(cursors).toEqual(["cursor-1"]));
      await waitFor(() => expect(document.querySelector('[data-session-ref="local:old-2"]')).not.toBeNull());

      // After page 2 advances the descriptor, a fresh observer re-arms for the remaining row.
      const secondObserver = RailBoundaryObserver.observers.at(-1);
      expect(secondObserver).not.toBe(firstObserver);
      await act(async () => {
        secondObserver?.emit(true);
      });
      await waitFor(() => expect(cursors).toEqual(["cursor-1", "cursor-2"]));
      await waitFor(() => expect(document.querySelector('[data-session-ref="local:old-3"]')).not.toBeNull());
    } finally {
      vi.unstubAllGlobals();
      RailBoundaryObserver.observers = [];
    }
  });

  test("collapsed archive date folds pause archived overflow auto-loading until a fold opens", async () => {
    vi.stubGlobal("IntersectionObserver", RailBoundaryObserver);
    try {
      const client = new FakeClient("ready");
      const cursors: Array<string | undefined> = [];
      client.on("evener/archived/list", (params) => {
        cursors.push(params.cursor);
        return { sessions: [archivedRow(2)], total: 3 };
      });
      connectionStore.getState().connect(client);
      const foldId = railNodeExports.archiveDateFoldId("archivedgroup:p", "unknown");
      localStorage.setItem(
        EXPANSION_STORAGE_KEY,
        JSON.stringify({ "section:archived": true, "archivedgroup:p": true, [foldId]: false }),
      );
      installState([archivedCatalog(3), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
      installList([archivedRow(0), archivedRow(1)], 3, "cursor-1");
      render(<Rail />, client);

      expect(screen.getByTestId("rail-row-overflow")).toBeTruthy();
      const overflowObservers = () =>
        RailBoundaryObserver.observers.filter((observer) => observer.options?.rootMargin === "200px");
      expect(overflowObservers()).toHaveLength(0);
      expect(cursors).toEqual([]);

      fireEvent.keyDown(screen.getByTestId("rail-row-archive-date").closest('[role="treeitem"]') as HTMLElement, {
        key: "Enter",
      });
      await waitFor(() => expect(overflowObservers().length).toBeGreaterThan(0));
      await act(async () => {
        overflowObservers().at(-1)?.emit(true);
      });
      await waitFor(() => expect(cursors).toEqual(["cursor-1"]));
    } finally {
      vi.unstubAllGlobals();
      RailBoundaryObserver.observers = [];
    }
  });

  test("a failing archived overflow auto-load does not retry in a loop while the row stays visible", async () => {
    vi.stubGlobal("IntersectionObserver", RailBoundaryObserver);
    try {
      const client = new FakeClient("ready");
      const cursors: Array<string | undefined> = [];
      client.on("evener/archived/list", (params) => {
        cursors.push(params.cursor);
        throw new Error("network down");
      });
      connectionStore.getState().connect(client);
      installState([archivedCatalog(3), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
      installList([archivedRow(0), archivedRow(1)], 3, "cursor-1");
      render(<Rail />, client);

      fireEvent.click(sectionDisclosure(/Archived sessions/));
      const archived = sectionRoot(/Archived sessions/);
      fireEvent.click(within(archived).getByText("Proj"));

      await act(async () => {
        RailBoundaryObserver.observers.at(-1)?.emit(true);
      });
      await waitFor(() => expect(cursors).toEqual(["cursor-1"]));
      await act(async () => {
        RailBoundaryObserver.observers.at(-1)?.emit(true);
      });
      expect(cursors).toEqual(["cursor-1"]);
    } finally {
      vi.unstubAllGlobals();
      RailBoundaryObserver.observers = [];
    }
  });

  test.each([
    ["archived_projects", true],
    ["test_runs", true],
    ["test_runs", false],
  ] as const)(
    "Archived pages %s when its continuation becomes visible (archived row loaded: %s)",
    async (catalog, hasArchived) => {
      vi.stubGlobal("IntersectionObserver", RailBoundaryObserver);
      try {
        const loadCatalog = vi.fn().mockResolvedValue(undefined);
        const active = catalog === "test_runs" ? [{ key: "active", name: "Active", session_count: 1 }] : [];
        const projects = hasArchived
          ? [...active, { key: "ap", name: "OldProj", session_count: 1, is_archived: true }]
          : active;
        localStorage.setItem(EXPANSION_STORAGE_KEY, JSON.stringify({ [PROJECTS_SECTION_KEY]: false }));
        installState([
          resource(
            { kind: "catalog", catalog, offset: 0, limit: 100 },
            {
              generation_id: "g1",
              revision: 1,
              projects,
              remaining: 5,
            },
          ),
        ]);
        navigationStore.setState({ loadCatalog });
        render(<Rail />);
        act(() => navigationStore.getState().setRowExpanded(ARCHIVED_SECTION_KEY, true));
        expect(screen.getAllByTestId("rail-row-overflow")).toHaveLength(1);
        await act(async () => {
          RailBoundaryObserver.observers.at(-1)?.emit(true);
        });
        await waitFor(() => expect(loadCatalog).toHaveBeenCalledWith(catalog, projects.length, 100));
      } finally {
        vi.unstubAllGlobals();
        RailBoundaryObserver.observers = [];
      }
    },
  );

  test("a live section overflow row does not auto-load when it scrolls into view", async () => {
    vi.stubGlobal("IntersectionObserver", RailBoundaryObserver);
    try {
      const loadSection = vi.fn().mockResolvedValue({ error: null });
      installState([sectionResource("live", [summary({ title: "Live 1" })], 5)]);
      navigationStore.setState({ loadSection });
      render(<Rail />);
      expect(screen.getByTestId("rail-row-overflow")).toBeTruthy();
      expect(RailBoundaryObserver.observers).toHaveLength(0);
      expect(loadSection).not.toHaveBeenCalled();
    } finally {
      vi.unstubAllGlobals();
      RailBoundaryObserver.observers = [];
    }
  });

  describe("inline sessions board search (<= 899px)", () => {
    afterEach(() => {
      resetMobileViewportForTests();
    });

    test("renders the palette trigger without an inline filter on desktop, and swaps to an inline filter on phone and tablet", () => {
      installState([sectionResource("live", [summary({ ref: "local:s1", session_id: "s1", title: "Alpha" })])]);

      const desktop = render(<Rail />);
      expect(screen.getByTestId("rail-search")).toBeTruthy();
      expect(screen.queryByRole("searchbox")).toBeNull();
      desktop.unmount();

      const restoreTablet = installMobileViewport([MOBILE_QUERY, TABLET_QUERY]);
      resetMobileViewportForTests();
      try {
        const tablet = render(<Rail />);
        expect(screen.queryByTestId("rail-search")).toBeNull();
        expect(screen.getByTestId("rail-settings")).toBeTruthy();
        const tabletFilter = within(screen.getByTestId("rail-header")).getByRole("searchbox") as HTMLInputElement;
        expect(tabletFilter.type).toBe("text");
        expect(tabletFilter.getAttribute("role")).toBe("searchbox");
        tablet.unmount();
      } finally {
        restoreTablet();
      }

      const restorePhone = installMobileViewport(MOBILE_QUERY);
      resetMobileViewportForTests();
      try {
        render(<MobilePanel rail={<Rail />} open onClose={vi.fn()} />);
        const drawer = screen.getByRole("dialog");
        expect(within(drawer).queryByTestId("rail-search")).toBeNull();
        expect(within(drawer).getByTestId("rail-settings")).toBeTruthy();
        expect(within(drawer).getByRole("searchbox")).toBeTruthy();
      } finally {
        restorePhone();
      }
    });

    test("retains rail-search and the three-line Live reading target on narrowed fine-pointer desktop windows below 900px", () => {
      const restoreNarrowDesktop = installMobileViewport([MOBILE_QUERY, TABLET_QUERY, FINE_HOVER_POINTER_QUERY]);
      resetMobileViewportForTests();
      try {
        installState([
          sectionResource("live", [
            summary({ ref: "local:s1", session_id: "s1", title: "Alpha", updated_at: new Date().toISOString() }),
          ]),
        ]);
        render(<Rail />);
        expect(screen.getByTestId("rail-search")).toBeTruthy();
        expect(screen.getByTestId("rail-settings")).toBeTruthy();
        expect(within(screen.getByTestId("rail-header")).getByRole("searchbox")).toBeTruthy();
        const row = document.querySelector<HTMLElement>('[data-session-ref="local:s1"]');
        expect(row).not.toBeNull();
        // The Live row is three lines even in this compact-by-pointer layout;
        // its age lives in the metadata line inside the title's target.
        expect(within(row!).getByTestId("rail-row-time")).toBeTruthy();
        const title = within(row!).getByTestId("rail-row-title");
        expect(within(title).getByTestId("rail-row-time")).toBeTruthy();
      } finally {
        restoreNarrowDesktop();
      }
    });

    test("filters sessions in place by title, subtitle/status, project, and remote host, hiding empty sections and auto-expanding matches", () => {
      const restoreViewport = installMobileViewport([MOBILE_QUERY, TABLET_QUERY]);
      resetMobileViewportForTests();
      try {
        const liveQuestion = summary({
          ref: "local:q1",
          session_id: "q1",
          title: "Deploy check",
          project: "Alpha",
          state: "awaiting",
          ask_pending: true,
          question: { text: "Should we roll forward?", count: 1 },
        });
        const liveWorking = summary({
          ref: "buildbox:w1",
          host_id: "buildbox",
          session_id: "w1",
          title: "CI runner",
          project: "Beta",
          state: "active",
          running_job_intent: "Running integration matrix",
        });
        const pinnedSession = summary({
          ref: "local:pin1",
          session_id: "pin1",
          title: "Weekly triage",
          project: "Ops",
          state: "idle",
        });
        const collapsedProjectSession = summary({
          ref: "local:p1",
          session_id: "p1",
          title: "Refactor parser",
          project: "Gamma",
          state: "idle",
          live: false,
          dormant: true,
        });
        const archivedMatch = summary({
          ref: "local:arch1",
          session_id: "arch1",
          title: "Legacy migration",
          project: "Gamma",
          state: "closed",
          live: false,
        });

        installState(
          [
            sectionResource("live", [liveQuestion, liveWorking]),
            sectionResource("needs_you", [liveQuestion]),
            resource(
              { kind: "pin_catalog", offset: 0, limit: 100 },
              {
                generation_id: "g1",
                revision: 1,
                pin_sections: [{ id: "sec-ops", name: "Urgent", count: 1 }],
                remaining: 0,
              },
            ),
            resource(
              { kind: "pin_section", sectionId: "sec-ops", offset: 0, limit: 50 },
              { generation_id: "g1", revision: 1, section_id: "sec-ops", sessions: [pinnedSession], remaining: 0 },
            ),
            resource(
              { kind: "catalog", catalog: "projects", offset: 0, limit: 100 },
              {
                generation_id: "g1",
                revision: 1,
                projects: [
                  { key: "gamma", name: "Gamma", default_expanded: false, session_count: 2, more_archived: 1 },
                ],
                remaining: 0,
              },
            ),
            projectResource("gamma", [collapsedProjectSession]),
          ],
          manifest({
            sources: [
              { id: "local", label: "Local", kind: "local", online: true },
              { id: "buildbox", label: "Build Box", kind: "ssh", online: true },
            ],
            sections: { live: { count: 2 }, needs_you: { count: 1 }, pin_sections: { count: 1 } },
            catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
          }),
        );
        archivedListStore.setState({
          lists: {
            [archivedListKey("projects", "gamma")]: {
              rows: [archivedMatch],
              total: 1,
              loaded: true,
              loading: false,
              error: null,
            },
          },
        });
        render(<Rail />);

        // Before filtering: collapsed project and archived sessions are closed.
        expect(document.querySelector('[data-session-ref="local:p1"]')).toBeNull();
        expect(document.querySelector('[data-session-ref="local:arch1"]')).toBeNull();
        expect(screen.getByRole("button", { name: "Organize by" })).toBeTruthy();

        const filter = screen.getByRole("searchbox") as HTMLInputElement;

        // Match by pending question subtitle: only Needs you row stays, other sections hide.
        fireEvent.change(filter, { target: { value: "roll forward" } });
        expect(screen.queryByRole("button", { name: "Organize by" })).toBeNull();
        expect(document.querySelector('[data-session-ref="local:q1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="buildbox:w1"]')).toBeNull();
        expect(document.querySelector('[data-session-ref="local:pin1"]')).toBeNull();
        expect(screen.queryByRole("button", { name: /^Urgent/i })).toBeNull();
        expect(screen.queryByRole("button", { name: /^Archived sessions/i })).toBeNull();

        // Match by remote host display name and running job intent.
        fireEvent.change(filter, { target: { value: "build box" } });
        expect(document.querySelector('[data-session-ref="buildbox:w1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:q1"]')).toBeNull();

        fireEvent.change(filter, { target: { value: "INTEGRATION MATRIX" } });
        expect(document.querySelector('[data-session-ref="buildbox:w1"]')).not.toBeNull();

        // Match by dormant status text.
        fireEvent.change(filter, { target: { value: "not started" } });
        expect(document.querySelector('[data-session-ref="local:p1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:q1"]')).toBeNull();

        // The status word a row displays on its second line is searchable.
        fireEvent.change(filter, { target: { value: stateWord("idle") } });
        expect(document.querySelector('[data-session-ref="local:pin1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:q1"]')).toBeNull();

        // Match by project name auto-expands collapsed project and collapsed Archived sessions.
        fireEvent.change(filter, { target: { value: "gamma" } });
        expect(screen.queryByRole("button", { name: "Organize by" })).toBeNull();
        expect(document.querySelector('[data-session-ref="local:p1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:arch1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:q1"]')).toBeNull();

        // Match inside pinned category preserves category heading and hides unmatched sections.
        fireEvent.change(filter, { target: { value: "weekly triage" } });
        expect(document.querySelector('[data-session-ref="local:pin1"]')).not.toBeNull();
        expect(screen.getByRole("button", { name: /^Urgent/i })).toBeTruthy();
        expect(screen.queryByRole("button", { name: /^Live/i })).toBeNull();

        // Selecting a matching session on the persistent tablet board opens it while keeping the filter active.
        fireEvent.click(screen.getByText("Weekly triage"));
        expect(window.location.pathname).toBe("/s/local%3Apin1");
        expect(filter.value).toBe("weekly triage");

        // Clearing via the clear button restores normal expansion state (collapsed stays collapsed) and returns focus.
        fireEvent.click(screen.getByTestId("rail-filter-clear"));
        expect(filter.value).toBe("");
        expect(document.activeElement).toBe(filter);
        expect(screen.queryByTestId("rail-filter-clear")).toBeNull();
        expect(screen.getByRole("button", { name: "Organize by" })).toBeTruthy();
        expect(document.querySelector('[data-session-ref="local:q1"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:p1"]')).toBeNull();
        expect(document.querySelector('[data-session-ref="local:arch1"]')).toBeNull();
        window.history.replaceState({}, "", "/");
      } finally {
        restoreViewport();
      }
    });

    test("keeps unloaded idle projects and archived project stubs visible collapsed when matched by name and loads them on expand", () => {
      const restoreViewport = installMobileViewport([MOBILE_QUERY, TABLET_QUERY]);
      resetMobileViewportForTests();
      try {
        installState(
          [
            resource(
              { kind: "catalog", catalog: "projects", offset: 0, limit: 100 },
              {
                generation_id: "g1",
                revision: 1,
                projects: [
                  {
                    key: "delta",
                    name: "Delta",
                    default_expanded: false,
                    session_count: 2,
                    members: [{ key: "delta-remote", source: "build-host", working_dir: "/srv/delta-mirror" }],
                  },
                ],
                remaining: 0,
              },
            ),
            resource(
              { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 },
              {
                generation_id: "g1",
                revision: 1,
                projects: [{ key: "old-delta", name: "Delta Legacy", session_count: 1 }],
                remaining: 0,
              },
            ),
          ],
          manifest({
            sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
            catalogs: { projects: { count: 1 }, archived_projects: { count: 1 }, test_runs: { count: 0 } },
          }),
        );
        const loadProject = vi.fn().mockResolvedValue(undefined);
        navigationStore.setState({ loadProject });
        render(<Rail />);

        fireEvent.change(screen.getByRole("searchbox"), { target: { value: "delta" } });
        const unloadedProject = screen.getByRole("treeitem", { name: /^Delta$/i });
        expect(unloadedProject.getAttribute("aria-expanded")).toBe("false");
        const unloadedArchived = screen.getByRole("treeitem", { name: /^Delta Legacy$/i });
        expect(unloadedArchived.getAttribute("aria-expanded")).toBe("false");

        fireEvent.click(within(unloadedProject).getByText("Delta"));
        expect(unloadedProject.getAttribute("aria-expanded")).toBe("true");
        expect(loadProject).toHaveBeenCalledWith("delta");
      } finally {
        restoreViewport();
      }
    });

    test("keeps an unloaded coalesced project visible when the filter matches a member working directory", () => {
      const restoreViewport = installMobileViewport([MOBILE_QUERY, TABLET_QUERY]);
      resetMobileViewportForTests();
      try {
        installState(
          [
            resource(
              { kind: "catalog", catalog: "projects", offset: 0, limit: 100 },
              {
                generation_id: "g1",
                revision: 1,
                projects: [
                  {
                    key: "delta",
                    name: "Delta",
                    default_expanded: false,
                    session_count: 2,
                    members: [{ key: "delta-remote", source: "build-host", working_dir: "/srv/delta-mirror" }],
                  },
                ],
                remaining: 0,
              },
            ),
          ],
          manifest({
            sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
            catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
          }),
        );
        const loadProject = vi.fn().mockResolvedValue(undefined);
        navigationStore.setState({ loadProject });
        render(<Rail />);

        fireEvent.change(screen.getByRole("searchbox"), { target: { value: "delta-mirror" } });
        const memberMatched = screen.getByRole("treeitem", { name: /^Delta$/i });
        expect(memberMatched.getAttribute("aria-expanded")).toBe("false");
        fireEvent.click(within(memberMatched).getByText("Delta"));
        expect(memberMatched.getAttribute("aria-expanded")).toBe("true");
        expect(loadProject).toHaveBeenCalledWith("delta");
      } finally {
        restoreViewport();
      }
    });

    test("Escape clears a non-empty filter before closing the phone drawer, and ArrowDown moves focus into the filtered tree", () => {
      const restoreViewport = installMobileViewport(MOBILE_QUERY);
      resetMobileViewportForTests();
      try {
        installState([
          sectionResource("live", [
            summary({ ref: "local:a", session_id: "a", title: "Alpha task" }),
            summary({ ref: "local:b", session_id: "b", title: "Beta task" }),
          ]),
        ]);
        const onClose = vi.fn();
        render(<MobilePanel rail={<Rail />} open onClose={onClose} />);

        const filter = screen.getByRole("searchbox") as HTMLInputElement;
        act(() => filter.focus());
        fireEvent.change(filter, { target: { value: "beta" } });
        expect(document.querySelector('[data-session-ref="local:b"]')).not.toBeNull();
        expect(document.querySelector('[data-session-ref="local:a"]')).toBeNull();

        // ArrowDown moves keyboard focus into the filtered tree.
        fireEvent.keyDown(filter, { key: "ArrowDown" });
        expect(document.activeElement?.getAttribute("role")).toBe("treeitem");

        // First Escape on non-empty filter clears query without dismissing the drawer.
        act(() => filter.focus());
        fireEvent.keyDown(filter, { key: "Escape" });
        expect(filter.value).toBe("");
        expect(onClose).not.toHaveBeenCalled();
        expect(document.querySelector('[data-session-ref="local:a"]')).not.toBeNull();

        // Second Escape on empty filter bubbles to the Sheet and closes the drawer.
        fireEvent.keyDown(filter, { key: "Escape" });
        expect(onClose).toHaveBeenCalledTimes(1);
      } finally {
        restoreViewport();
      }
    });

    test("shows an empty-filter status with clear action on zero matches and suppresses archive auto-load while filtering", async () => {
      const restoreViewport = installMobileViewport(MOBILE_QUERY);
      resetMobileViewportForTests();
      vi.stubGlobal("IntersectionObserver", RailBoundaryObserver);
      try {
        const client = new FakeClient("ready");
        const cursors: Array<string | undefined> = [];
        client.on("evener/archived/list", (params) => {
          cursors.push(params.cursor);
          return { sessions: [archivedRow(2)], total: 4 };
        });
        connectionStore.getState().connect(client);
        installState([archivedCatalog(4), projectResource("p", [summary({ ref: "local:now", title: "Now" })])]);
        installList([archivedRow(0), archivedRow(1)], 4, "cursor-1");
        render(<Rail />, client);

        const filter = screen.getByRole("searchbox") as HTMLInputElement;
        fireEvent.change(filter, { target: { value: "no-such-session-xyz" } });

        const status = screen.getByRole("status");
        expect(status).toBeTruthy();
        expect(document.querySelectorAll('[role="treeitem"]')).toHaveLength(0);
        expect(screen.queryByTestId("rail-row-overflow")).toBeNull();
        expect(RailBoundaryObserver.observers).toHaveLength(0);
        expect(cursors).toEqual([]);

        // Filter matching one archived row auto-expands Archived without mounting an overflow observer.
        fireEvent.change(filter, { target: { value: "old run 0" } });
        expect(document.querySelector('[data-session-ref="local:old-0"]')).not.toBeNull();
        expect(screen.queryByTestId("rail-row-overflow")).toBeNull();
        expect(RailBoundaryObserver.observers).toHaveLength(0);

        // Clear from the empty-filter state button restores the list.
        fireEvent.change(filter, { target: { value: "no-such-session-xyz" } });
        fireEvent.click(within(screen.getByRole("status")).getByRole("button"));
        expect(filter.value).toBe("");
        expect(screen.queryByRole("status")).toBeNull();
      } finally {
        vi.unstubAllGlobals();
        RailBoundaryObserver.observers = [];
        restoreViewport();
      }
    });

    test("resets any active mobile filter when crossing to desktop width", () => {
      let matchesMobile = true;
      const listeners = new Set<(event: MediaQueryListEvent) => void>();
      const original = window.matchMedia;
      window.matchMedia = ((media: string) => ({
        get matches() {
          return media === MOBILE_QUERY ? matchesMobile : false;
        },
        media,
        addEventListener: (_: string, listener: (event: MediaQueryListEvent) => void) => listeners.add(listener),
        removeEventListener: (_: string, listener: (event: MediaQueryListEvent) => void) => listeners.delete(listener),
      })) as unknown as typeof window.matchMedia;
      resetMobileViewportForTests();
      try {
        installState([
          sectionResource("live", [
            summary({ ref: "local:a", session_id: "a", title: "Alpha" }),
            summary({ ref: "local:b", session_id: "b", title: "Beta" }),
          ]),
        ]);
        render(<Rail />);
        fireEvent.change(screen.getByRole("searchbox"), { target: { value: "beta" } });
        expect(document.querySelector('[data-session-ref="local:a"]')).toBeNull();

        matchesMobile = false;
        act(() => {
          for (const listener of listeners) listener({ matches: false } as MediaQueryListEvent);
        });
        expect(screen.queryByRole("searchbox")).toBeNull();
        expect(screen.getByTestId("rail-search")).toBeTruthy();
        expect(document.querySelector('[data-session-ref="local:a"]')).not.toBeNull();
      } finally {
        window.matchMedia = original;
      }
    });

    test("RailCreateActionProvider suppresses the in-list New session row and native createButton messages", () => {
      const ua = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerWorkspaceControls/1");
      const postMessage = vi.fn<(message: string) => void>();
      vi.stubGlobal("ReactNativeWebView", { postMessage });
      try {
        installState([sectionResource("live", [summary()])]);
        render(
          <RailCreateActionProvider value={true}>
            <Rail />
          </RailCreateActionProvider>,
        );
        expect(screen.queryByTestId("rail-new-session")).toBeNull();
        const createMessages = postMessage.mock.calls.filter(([json]) => JSON.parse(json).type === "createButton");
        expect(createMessages).toEqual([]);
      } finally {
        ua.mockRestore();
        vi.unstubAllGlobals();
      }
    });
  });
});

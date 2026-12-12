import type { EvenerWatchInfo, NavigationManifest, ThreadReadResponse } from "@evener/appwire-client";
import { hydrateThread } from "@evener/appwire-client";
import {
  keyID,
  type NormalizedResource,
  navigationOwnedContainerKey,
  navigationRootContainerKey,
  navigationViewScope,
  normalizedGraphFromSnapshot,
  quotaWaitState,
  type ResourceKey,
  type ResourceState,
} from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { manifest } from "@evener/appwire-client/testing/navigation";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { lazy } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, test, vi } from "vitest";
import { accessibleName } from "../../accessibleNameTestUtils";
import { installMobileViewport } from "../../panes/session/testing/mobileViewport";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { resetEntryTranscriptRoutesForTests } from "../../stores/entryTranscriptRoutes";
import { selectRailModel } from "../../stores/navigation/selectors";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { outlineSessionForTests } from "../../stores/outlineTranscriptSync";
import { activityDetailsThread } from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { blockBody, mediaBlock, readModuleCss, topRuleBlock } from "../../styles/cssBlock";
import { LONG_PRESS_MS } from "../../widgets/hovercard";
import { hoverForTooltip } from "../../widgets/tooltip/tooltipTestUtils";
import { Tree, type TreeRowInfo } from "../../widgets/tree";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../activitybar/activitySidebarStore";
import { registerPaneForTests } from "../paneRegistry";
import { MOBILE_QUERY, SHORT_VIEWPORT_QUERY, TIGHT_VIEWPORT_QUERY } from "../useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { railUnreadClassifier } from "./liveBands";
import {
  watchGloss as domainWatchGloss,
  RailFlatContext,
  RailRow,
  type RailRowActions,
  watchCadenceLabel,
  watchDurationLabel,
} from "./RailRow";
import railStyles from "./RailRow.module.css";
import {
  type BandRailNode,
  type HostRailNode,
  type LoadingRailNode,
  type OverflowRailNode,
  type ProjectRailNode,
  type RailProject,
  type RailSession,
  type SessionRailNode,
  sessionNodes,
} from "./railNodes";
import { RailTickProvider } from "./railNow";
import { RailRenderObserver } from "./railRenderObserver";

const RAIL_CSS = readModuleCss(import.meta.url, "RailRow.module.css");

function nestedRuleBlock(css: string, selector: string): string {
  const selectorStart = css.indexOf(selector);
  if (selectorStart === -1) throw new Error(`RailRow.module.css is missing ${selector}`);
  const openBrace = css.indexOf("{", selectorStart);
  if (openBrace === -1) throw new Error(`RailRow.module.css has no block for ${selector}`);
  return blockBody(css, openBrace);
}

// "Pin this session…" mounts the real PinSectionPicker, which reads
// pin sections from the navigation store's bounded pin-catalog resource
// (loadPinCatalogPages + selectPinSections). Seed the store with a pin_catalog resource and
// stub loadPinCatalogPages so the picker's mount effect resolves without a
// real network fetch.
const pinKey = { kind: "pin_catalog" as const, offset: 0, limit: 100 };
const generation = "generation_test";

type LoadPinCatalogPages = (force?: boolean) => Promise<void>;

function seedPinCatalogForPicker(): void {
  const resource: ResourceState = {
    key: pinKey,
    data: {
      generation_id: generation,
      revision: 1,
      pin_sections: [{ id: "sec_1", name: "Client", count: 0 }],
      remaining: 0,
    },
    loadedRevision: 1,
    targetRevision: 1,
    forceToken: 0,
    etag: "a",
    loading: false,
    stale: false,
    error: null,
    generationID: generation,
  };
  navigationStore.setState({ mode: "v3", resources: new Map([[keyID(resource.key), resource]]) });
  navigationStore.setState({ loadPinCatalogPages: vi.fn(async () => undefined) as LoadPinCatalogPages });
}

// Seeds the manifest's launch sources, which a row's host badge/offline
// affordance derives from (Component 06b). A row whose host the manifest does
// not name reads as online, so the default empty manifest adds no affordance.
function seedSources(
  sources: NavigationManifest["sources"],
  overrides: Partial<ResourceState<NavigationManifest>> = {},
): void {
  const resource: ResourceState<NavigationManifest> = {
    key: { kind: "manifest" },
    data: manifest({ sources }),
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: "e",
    loading: false,
    stale: false,
    error: null,
    generationID: generation,
    ...overrides,
  };
  navigationStore.setState({ manifest: resource });
}

function PaneFixture() {
  return <div>pane</div>;
}

beforeAll(() => {
  // Minimal, test-only pane registrations (TreeDrawer.test.tsx's precedent):
  // the workspace store's openPane refuses an unregistered type.
  registerPaneForTests<{ ref: string }>({
    id: "session",
    title: () => "Session",
    component: lazy(() => Promise.resolve({ default: PaneFixture })),
  });
  for (const id of ["sessionTasks", "sessionDetails"] as const) {
    registerPaneForTests<{ ref: string }>({
      id,
      title: () => id,
      component: lazy(() => Promise.resolve({ default: PaneFixture })),
    });
  }
});

test.each([
  { title: "Short", sidebarRight: 280, rowHeight: 40, left: "292px", top: "272px" },
  { title: "A much longer nested session title", sidebarRight: 280, rowHeight: 40, left: "292px", top: "272px" },
  { title: "Short", sidebarRight: 360, rowHeight: 60, left: "372px", top: "282px" },
  { title: "A much longer nested session title", sidebarRight: 360, rowHeight: 60, left: "372px", top: "282px" },
])("session card measures sidebar and owning row for $title", ({ title, sidebarRight, rowHeight, left, top }) => {
  vi.stubGlobal("innerWidth", 1000);
  vi.stubGlobal("innerHeight", 800);
  const activate = vi.fn();
  const rect = vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    if (this.hasAttribute("data-sidebar-rail")) return new DOMRect(0, 0, sidebarRight, 800);
    if (this.getAttribute("role") === "treeitem") return new DOMRect(20, 300, 220, rowHeight);
    return new DOMRect(80, 310, title.length * 5, 16);
  });
  const width = vi.spyOn(HTMLElement.prototype, "offsetWidth", "get").mockReturnValue(240);
  const height = vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(96);
  try {
    render(
      <div data-sidebar-rail>
        <div role="treeitem" tabIndex={0}>
          <RailRow node={sessionRailNode(apiNode({ title }))} info={info({ activate })} actions={actions()} />
        </div>
      </div>,
    );
    const row = screen.getByRole("treeitem");
    const card = hoverForTooltip(screen.getByRole("button", { name: title }));
    expect(card.style.left).toBe(left);
    expect(card.style.top).toBe(top);
    expect(card.parentElement).toBe(document.body);
    expect(activate).not.toHaveBeenCalled();
    expect(within(card).getByText("Proj")).toBeTruthy();

    fireEvent.mouseLeave(screen.getByRole("button", { name: title }));
    act(() => row.focus());
    expect(screen.getByRole("tooltip").style.left).toBe(left);
    expect(row.getAttribute("aria-describedby")).toBe(screen.getByRole("tooltip").id);
    expect(document.activeElement).toBe(row);
    fireEvent.click(screen.getByRole("button", { name: title }));
    expect(activate).toHaveBeenCalledOnce();
  } finally {
    rect.mockRestore();
    width.mockRestore();
    height.mockRestore();
  }
});

beforeEach(() => {
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  resetThreadsStoreForTests();
  seedPinCatalogForPicker();
  resetActivitySidebarStoreForTests();
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  resetNavigationStoreForTests();
  resetThreadsStoreForTests();
  resetEntryTranscriptRoutesForTests();
});

function apiNode(overrides: Partial<RailSession> = {}): RailSession {
  return {
    row_id: "project:p1:local:a",
    ref: "local:a",
    host_id: "local",
    session_id: "a",
    title: "Fix flaky test",
    project: "Proj",
    state: "idle",
    kind: "session",
    live: true,
    children: [],
    ...overrides,
  };
}

/** The updated_at anchor a fixture's relative age is measured from: an ISO
 * instant `minutes` before now. Zero is "just updated", which reads as "now". */
function minutesAgo(minutes: number): string {
  return new Date(Date.now() - minutes * 60_000).toISOString();
}

function apiProject(overrides: Partial<RailProject> = {}): RailProject {
  return {
    key: "p1",
    name: "Proj",
    sessions: [],
    more_current: 0,
    more_recent: 0,
    more_archived: 0,
    loaded: false,
    nextOffsets: {},
    ...overrides,
  };
}

/** A project summary stamped with the owning sources the navigation read model
 * carries (component 06a's field; RailProject's own interface on this branch
 * predates it, so the row reads it structurally). */
function withSources(project: RailProject, sources: string[]): RailProject {
  return { ...project, sources } as RailProject;
}

function sessionRailNode(session: RailSession, overrides: Partial<SessionRailNode> = {}): SessionRailNode {
  return { id: session.row_id, kind: "session", session, expanded: false, children: [], ...overrides };
}

// The Cadence state the rendered row's signal dot draws.
function signalState(): string | null {
  return screen.getByTestId("rail-row-signal").querySelector("[data-state]")?.getAttribute("data-state") ?? null;
}

function projectRailNode(project: RailProject, children: ProjectRailNode["children"] = []): ProjectRailNode {
  return { id: `projectnode:${project.key}`, kind: "project", project, expanded: false, children };
}

function loadingRailNode(): LoadingRailNode {
  return { id: "loading-1", kind: "loading" };
}

function overflowRailNode(count: number): OverflowRailNode {
  return { id: "projectnode:p1:overflow", kind: "overflow", count, pages: [] };
}

function hostGroupNode(overrides: Partial<HostRailNode> = {}): HostRailNode {
  return {
    id: "host:devbox",
    kind: "host",
    host: { id: "devbox", label: "devbox", online: true },
    expanded: true,
    children: [],
    ...overrides,
  };
}

function watchGloss(info: EvenerWatchInfo): string {
  return domainWatchGloss({
    ownerRef: "ref_owner",
    sourceRef: "ref_owner",
    receiverRef: "ref_owner",
    state: info.active ? "armed" : "ended",
    watch: info,
  });
}

function watchSummary(overrides: Partial<EvenerWatchInfo> = {}): EvenerWatchInfo {
  return {
    id: "watch-1",
    source: "self",
    deliveries: 0,
    createdAt: "2026-09-12T19:00:00Z",
    active: true,
    ...overrides,
  };
}

function info(overrides: Partial<TreeRowInfo> = {}): TreeRowInfo {
  return {
    depth: 0,
    expanded: false,
    hasChildren: false,
    focused: false,
    toggle: vi.fn(),
    activate: vi.fn(),
    ...overrides,
  };
}

function actions(overrides: Partial<RailRowActions> = {}): RailRowActions {
  return {
    onOpenOverview: vi.fn(),
    onRowDialogChange: vi.fn(),
    onRenameSession: vi.fn().mockResolvedValue(undefined),
    onShutdownSession: vi.fn().mockResolvedValue(undefined),
    onForceStopSession: vi.fn().mockResolvedValue(undefined),
    onPinSession: vi.fn().mockResolvedValue(undefined),
    onUnpinRequest: vi.fn().mockResolvedValue(undefined),
    onToggleArchiveSession: vi.fn().mockResolvedValue(undefined),
    onDeleteSession: vi.fn().mockResolvedValue(undefined),
    onToggleFavoriteProject: vi.fn(),
    onToggleArchiveProject: vi.fn(),
    onDeleteProjectRequest: vi.fn(),
    ...overrides,
  };
}

// renderRow mounts a top-level local session row with the menu fully
// populated (renameable, live, deletable), the way the rail's own tiers
// would render it.
function renderRow(sessionOverrides: Partial<RailSession> = {}, acts: RailRowActions = actions()) {
  const session = apiNode({ rename: true, ...sessionOverrides });
  render(<RailRow node={sessionRailNode(session)} info={info()} actions={acts} />);
  return session;
}

async function openMenu(name: RegExp | string) {
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name }));
  return user;
}

test("rail menu omits Notes regardless of hydrated capability", async () => {
  renderRow({ state: "ended", live: false });
  await openMenu(/actions for/i);
  expect(screen.queryByRole("menuitem", { name: "Notes" })).toBeNull();
  expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
});

function normalizedRailResource(
  key: Extract<ResourceKey, { kind: "project_page" | "pin_section" }>,
  parentOverrides: Partial<RailSession> = {},
  childOverrides: Partial<RailSession> = {},
): NormalizedResource {
  const parentKey = `${navigationViewScope(key)}/entity/${"1".repeat(64)}`;
  const childKey = `${navigationViewScope(key)}/entity/${"2".repeat(64)}`;
  return {
    key,
    graph: normalizedGraphFromSnapshot({
      metadata: {},
      entities: [
        {
          key: parentKey,
          kind: "session",
          value: apiNode({ ref: "parent", title: "Parent", children: [], ...parentOverrides }),
        },
        {
          key: childKey,
          kind: "session",
          value: apiNode({ ref: "child", title: "Child", children: [], ...childOverrides }),
        },
      ],
      containers: [
        {
          key: navigationRootContainerKey(key, "sessions"),
          owner: { kind: "resource_root", slot: "sessions" },
          children: [parentKey],
        },
        {
          key: navigationOwnedContainerKey(parentKey, "children"),
          owner: { kind: "entity", entityKey: parentKey, slot: "children" },
          children: [childKey],
        },
        {
          key: navigationOwnedContainerKey(childKey, "children"),
          owner: { kind: "entity", entityKey: childKey, slot: "children" },
          children: [],
        },
      ],
    }),
    version: { generationId: generation, revision: 1, etag: "v3" },
    presence: "present",
  };
}

test.each([
  [
    "archived project page",
    { kind: "project_page", projectKey: "project", tier: "archived", offset: 0, limit: 50 },
    { tier: "archived", project_key: "project" },
    "Unarchive",
  ],
  [
    "pinned section",
    { kind: "pin_section", sectionId: "research", offset: 0, limit: 50 },
    { pin_section_id: "research" },
    "Unpin",
  ],
] as const)(
  "normalized V2 %s preserves context through recursive rail projection and actions",
  async (_name, key, context, action) => {
    const resource = normalizedRailResource(key);
    const model = selectRailModel(resource);
    const parent = [...model.sessions.values()].find((session) => session.ref === "parent");
    const child = [...model.sessions.values()].find((session) => session.ref === "child");
    expect(parent).toMatchObject(context);
    expect(child).toMatchObject(context);
    if (!parent) throw new Error("expected projected parent session");

    const acts = actions();
    render(<RailRow node={sessionRailNode(parent)} info={info()} actions={acts} />);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: action }));
    if (action === "Unarchive") expect(acts.onToggleArchiveSession).toHaveBeenCalledWith(parent);
    else expect(acts.onUnpinRequest).toHaveBeenCalledWith(parent);
  },
);

// A row only spends its signal gutter on running, needs-you, or broken.
describe("signal gutter", () => {
  test.each(["ended", "idle", "notLoaded", ""] as const)("state %s shows no dot and holds no slot", (state) => {
    render(<RailRow node={sessionRailNode(apiNode({ state }))} info={info()} actions={actions()} />);
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
  });

  test("a project row's rollup state follows the same rule", () => {
    const { rerender } = render(
      <RailRow node={projectRailNode(apiProject({ rollup_state: "active" }))} info={info()} actions={actions()} />,
    );
    expect(within(screen.getByTestId("rail-row-signal")).getByRole("img", { name: "Working" })).toBeTruthy();

    rerender(
      <RailRow node={projectRailNode(apiProject({ rollup_state: "ended" }))} info={info()} actions={actions()} />,
    );
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
  });

  test("a project row with no rollup state at all shows no dot and holds no slot", () => {
    render(<RailRow node={projectRailNode(apiProject())} info={info()} actions={actions()} />);
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
  });
});

describe("compact session status", () => {
  test.each([
    ["active", "Working"],
    ["warning", "Needs you"],
    ["errored", "Failed"],
  ] as const)("state %s renders the %s indicator", (state, label) => {
    render(<RailRow node={sessionRailNode(apiNode({ state }))} info={info()} actions={actions()} />);

    const signal = screen.getByTestId("rail-row-signal");
    expect(within(signal).getByRole("img", { name: label })).toBeTruthy();
  });

  test("a finished awaiting turn has no signal dot and reads Idle", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "awaiting", ask_pending: false }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Idle")).toBeTruthy();
  });

  test("failed descendants never read as the row's own failure, and running children draw the working signal", () => {
    const session = apiNode({
      state: "idle",
      running_job_count: 2,
      subagents: { running: 1, failed: 1, done: 0 },
    });
    render(<RailRow node={sessionRailNode(session)} info={info()} actions={actions()} />);

    // A resting row waiting on running children has work in flight on its
    // behalf, and a failed child never becomes the row's own failure.
    expect(signalState()).toBe("working");
    expect(screen.queryByRole("img", { name: "Failed" })).toBeNull();
    expect(screen.queryByRole("img", { name: "Needs you" })).toBeNull();
  });

  test.each([
    ["active", "Working"],
    ["idle", null],
    ["awaiting", null],
    ["warning", "Needs you"],
  ] as const)("failed-only descendants preserve the parent's %s status", (state, expected) => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state, subagents: { running: 0, failed: 3, done: 46 } }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.queryByRole("img", { name: "Failed" })).toBeNull();
    if (expected === null) expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    else expect(screen.getByRole("img", { name: expected })).toBeTruthy();
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByTestId("session-progress-subagents").textContent?.match(/\d+/g)).toEqual(["49"]);
  });

  test.each(["awaiting", "warning"])("a %s question stays visible with running and failed children", (state) => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state, ask_pending: true, subagents: { running: 1, failed: 1, done: 0 } }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
    expect(screen.queryByRole("img", { name: "Failed" })).toBeNull();
  });

  test("a running descendant leaves a quiet session waiting on it, with the working spinner", () => {
    const session = apiNode({ state: "idle", subagents: { running: 1, failed: 0, done: 0 } });
    render(<RailRow node={sessionRailNode(session)} info={info()} actions={actions()} />);

    expect(signalState()).toBe("working");
  });

  test("a running job leaves a quiet session waiting, without a spinner", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "idle", running_job_count: 1 }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
  });

  test.each([
    ["job", { running_job_count: 1 }],
    ["subagent", { subagents: { running: 1, failed: 0, done: 0 } }],
  ] as const)("a non-blocking warning yields to running %s work", (_workKind, work) => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "warning", ask_pending: false, ...work }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Needs you" })).toBeNull();
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Working")).toBeTruthy();
  });

  // A pending question waits on a person and outranks work. A turn that merely
  // ended on needs_response is finished, so running work reads as working
  // (#2629).
  test("a pending question outranks running work", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "awaiting", ask_pending: true, running_job_count: 1 }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Question waiting")).toBeTruthy();
  });

  test("a needs_response rest with running work waits, not working and not needing you", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "awaiting", ask_pending: false, running_job_count: 1 }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    expect(screen.queryByRole("img", { name: "Needs you" })).toBeNull();
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
  });

  // A turn stopped on send_and_await_answer waits on a person, so running
  // background work never demotes the row: the dot and the hover card both
  // read the wait, not the work.
  test.each([
    ["job", { running_job_count: 1 }],
    ["subagent", { subagents: { running: 1, failed: 0, done: 0 } }],
  ] as const)("an awaited answer outranks running %s work", (_workKind, work) => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "awaiting", awaiting_answer: true, ...work }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Waiting for you")).toBeTruthy();
    expect(within(panel).queryByText("Question waiting")).toBeNull();
    expect(within(panel).queryByText("Idle")).toBeNull();
  });

  test("a pending approval outranks running work", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "active", approval_pending: true, running_job_count: 1 }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
  });

  test("the session's own failure outranks a pending approval", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "errored", approval_pending: true }))}
        info={info()}
        actions={actions()}
      />,
    );

    expect(screen.getByRole("img", { name: "Failed" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Needs you" })).toBeNull();
  });

  test("a session row keeps status context out of its visible face", () => {
    const session = apiNode({
      state: "active",
      project: "prime-radiant",
      host_id: "buildbox",
      branch: "sidebar-status-dots",
      running_job_count: 2,
      watch_count: 3,
      armed_watch_count: 1,
      subagents: { running: 1, failed: 0, done: 4 },
      pin_section_id: "research",
      model: "opus",
    });
    render(<RailRow node={sessionRailNode(session, { crossProjectTier: true })} info={info()} actions={actions()} />);

    expect(screen.queryByTestId("rail-row-activity")).toBeNull();
    expect(screen.queryByTestId("rail-row-watches")).toBeNull();
    expect(screen.queryByTestId("rail-row-subagent-tally")).toBeNull();
    expect(screen.queryByTestId("rail-row-host")).toBeNull();
    expect(screen.queryByTestId("favorite-star")).toBeNull();
    expect(screen.queryByText("prime-radiant")).toBeNull();
    expect(screen.queryByText("sidebar-status-dots")).toBeNull();
    expect(screen.queryByText("opus")).toBeNull();
  });

  test("hovering the title opens the session context panel", () => {
    const session = apiNode({
      state: "active",
      project: "prime-radiant",
      ref: "buildbox:a",
      host_id: "buildbox",
      branch: "sidebar-status-dots",
      updated_at: minutesAgo(2),
      running_job_count: 2,
      watch_count: 3,
      armed_watch_count: 1,
      subagents: { running: 5, failed: 3, done: 113 },
      tier: "archived",
    });
    render(<RailRow node={sessionRailNode(session)} info={info()} actions={actions()} />);

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    // The card composes the same About regions as the Overview pane, not a
    // rail-only eyebrow and property list.
    const summary = within(panel).getByRole("region", { name: "Summary" });
    const activity = within(panel).getByRole("region", { name: "Activity" });
    const workspace = within(panel).getByRole("region", { name: "Workspace" });
    const sessionRegion = within(panel).getByRole("region", { name: "Session" });

    const status = within(summary).getByTestId("rail-context-status");
    // The status is asserted structurally - its kind, its one decorative
    // dot, and that it says something - never by matching a hardcoded word.
    expect(status.getAttribute("data-status-kind")).toBe("state");
    expect(status.textContent?.trim()).not.toBe("");
    expect(status.querySelectorAll('[data-state="working"][aria-hidden="true"]')).toHaveLength(1);
    expect(within(summary).getByText("Fix flaky test")).toBeTruthy();

    expect(activity.querySelector("dl")).toBeTruthy();
    expect(within(activity).getByTestId("rail-context-jobs").textContent).toBe("2 running");
    expect(within(activity).getByTestId("session-progress-subagents").textContent?.match(/\d+/g)).toEqual(["5", "116"]);
    expect(within(activity).getByTestId("rail-context-watches").textContent).toBe("3 watches · 1 armed");

    expect(within(workspace).getByText("prime-radiant")).toBeTruthy();
    expect(within(workspace).getByText("buildbox")).toBeTruthy();
    expect(within(workspace).getByText("sidebar-status-dots")).toBeTruthy();
    expect(within(sessionRegion).getByText("archived")).toBeTruthy();
    expect(within(panel).getByTestId("session-details-updated").textContent?.match(/\d+/g)).toEqual(["2"]);
  });

  test("failed-only subagents share the terminal tally; no activity leaves no tally", () => {
    for (const count of [3, 0]) {
      renderRow({ subagents: { running: 0, failed: count, done: 0 } });
      const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
      const tally = within(panel).queryByTestId("session-progress-subagents");
      if (count) expect(tally?.textContent?.match(/\d+/g)).toEqual([String(count)]);
      else expect(tally).toBeNull();
      cleanup();
    }
  });

  // #3637: a working row's compact status names what the session last set out
  // to do, from the same evener/activity/read the native Board reads, instead
  // of the bare state word. The card is the only place this status appears,
  // and it mounts only while open, so the read runs only while someone is
  // looking.
  test("a working session's context status names its latest tool intent", async () => {
    const client = new FakeClient();
    // A multi-line intent must arrive whole: the status is the caller's own
    // words, not a truncated label, and the only glyph beside it is the
    // decorative state dot.
    const intent = "Reading the board's row tests.\nChecking the hover card's regions.";
    client.on("evener/activity/read", () => ({
      sessions: [
        {
          ref: "local:a",
          minutes: [0, 0, 0, 0, 0, 0, 0],
          runningSubagents: 0,
          quietForMs: 0,
          latestIntent: intent,
        },
      ],
    }));
    connectionStore.setState({ state: "ready", client });
    renderRow({ state: "active" });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    await waitFor(() =>
      expect(within(panel).getByTestId("rail-context-status").getAttribute("data-status-kind")).toBe("intent"),
    );
    const status = within(panel).getByTestId("rail-context-status");
    expect(status.textContent).toBe(intent);
    expect(status.querySelectorAll('[data-state="working"][aria-hidden="true"]')).toHaveLength(1);
  });

  // A working session whose model call waits out a usage limit until a known
  // reset is not just working: its status says it waits and resumes by itself
  // while the reset is ahead, and past it says the retry is pending while the
  // row's summary still names the wait - the daemon serves the wait's
  // summary until its end clears it.
  test.each([
    ["ahead", 90 * 60_000, true],
    ["passed", -60_000, true],
  ] as const)(
    "a working session whose quota wait resume time is %s (%d ms away) shows the quota status: %s",
    (_when, offsetMs, quota) => {
      const resumesAt = new Date(Date.now() + offsetMs).toISOString();
      renderRow({
        state: "active",
        failure: { title: "Usage limit reached", cause_kind: "provider", status: 429, resumes_at: resumesAt },
      });

      const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
      const kind = within(panel).getByTestId("rail-context-status").getAttribute("data-status-kind");
      expect(kind === "quota").toBe(quota);
    },
  );

  // The wait is a fact about the row, not only about its hover card: a glance
  // at the rail must say the session is waiting and not stuck.
  test.each([
    ["working with the resume time ahead", "active", 90 * 60_000, true],
    // A wait whose resume time has passed is still a wait while the row's
    // summary names it (the daemon serves the wait's summary until its end
    // clears it), so the row keeps the line - pending, not gone.
    ["working with the resume time passed", "active", -60_000, true],
    ["not working with the resume time ahead", "idle", 90 * 60_000, false],
  ] as const)("the row shows the quota wait for a session %s: %s", (_when, state, offsetMs, shown) => {
    const resumesAt = new Date(Date.now() + offsetMs).toISOString();
    renderRow({
      state,
      failure: { title: "Usage limit reached", cause_kind: "provider", status: 429, resumes_at: resumesAt },
    });

    const line = screen.queryByTestId("rail-row-quota-wait");
    expect(line !== null).toBe(shown);
    if (line) expect(line.closest("[data-session-ref]")).not.toBeNull();
  });

  // Contract: both surfaces draw the wait's words from one shared source;
  // this test pins the row's computed fact (the runway from the summary's
  // instant at this render) and its phase marker, never the sentence —
  // the copy itself is the shared source's, and wording changes must not
  // break tests.
  test("the row's wait line reads the shared wait words the pane's line uses", () => {
    const resumesAt = new Date(Date.now() + 90 * 60_000).toISOString();
    renderRow({
      state: "active",
      failure: { title: "Usage limit reached", cause_kind: "provider", status: 429, resumes_at: resumesAt },
    });
    const line = screen.getByTestId("rail-row-quota-wait");
    expect(line.getAttribute("data-passed-reset")).toBeNull();
    // The rendered runway is within one render-tick of the fixture's 90
    // minutes; the exact tick boundary is not this test's to pin.
    const remaining = Number(line.getAttribute("data-remaining-ms"));
    expect(remaining).toBeGreaterThan(89 * 60_000);
    expect(remaining).toBeLessThanOrEqual(90 * 60_000);
  });

  test("the row's wait line reads pending once the resume time passes, while its summary still names the wait", () => {
    const resumesAt = new Date(Date.now() - 60_000).toISOString();
    renderRow({
      state: "active",
      failure: { title: "Usage limit reached", cause_kind: "provider", status: 429, resumes_at: resumesAt },
    });
    // The phase, asserted structurally: the row's line carries the pending
    // marker, and the shared selector agrees about the summary it holds.
    const line = screen.getByTestId("rail-row-quota-wait");
    expect(line.getAttribute("data-passed-reset")).toBe("true");
    expect(quotaWaitState(resumesAt, Date.now())).toEqual({ phase: "pending" });
  });

  test("the row's quota wait counts down with the rail clock and turns pending at the resume time", () => {
    vi.useFakeTimers();
    try {
      const start = Date.parse("2026-01-01T00:00:00Z");
      vi.setSystemTime(start);
      render(
        <RailTickProvider>
          <RailRow
            node={sessionRailNode(
              apiNode({
                state: "active",
                failure: {
                  title: "Usage limit reached",
                  cause_kind: "provider",
                  status: 429,
                  resumes_at: new Date(start + 90 * 60_000).toISOString(),
                },
              }),
            )}
            info={info()}
            actions={actions()}
          />
        </RailTickProvider>,
      );
      const before = screen.getByTestId("rail-row-quota-wait").textContent;
      act(() => vi.advanceTimersByTime(60 * 60_000));
      const after = screen.getByTestId("rail-row-quota-wait").textContent;
      expect(after).not.toBe(before);
      act(() => vi.advanceTimersByTime(31 * 60_000));
      // Past the instant the row's own summary still names the wait, so the
      // line stays - pending, never a countdown leaping forward, and never
      // silence: the row is a read-sampled surface, and only a refreshed
      // summary showing no wait ends its line.
      expect(screen.getByTestId("rail-row-quota-wait").getAttribute("data-passed-reset")).toBe("true");
    } finally {
      vi.useRealTimers();
    }
  });

  // A tap opens the session. Holding the second line opens the same context
  // card as holding the name, and lifting the hold does not open the session.
  test.each(["(hover: none)", "(hover: hover)"])("a tap opens the session; a hold inspects it on %s", (hover) => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreViewport = installMobileViewport([MOBILE_QUERY, hover]);
    const touch = { button: 0, pointerId: 1, pointerType: "touch", clientX: 5, clientY: 5 };
    const rowInfo = info();
    try {
      render(
        <div role="treeitem" tabIndex={0}>
          <RailRow
            node={sessionRailNode(apiNode({ state: "awaiting", ask_pending: true }), { live: "question" })}
            info={rowInfo}
            actions={actions()}
          />
        </div>,
      );
      const title = screen.getByTestId("rail-row-title");
      const reason = screen.getByTestId("rail-row-why-text");

      // Real touch order: the pointer lifts, then the compatibility mousedown
      // focuses the row. That focus must not open the card on its own.
      fireEvent.pointerDown(title, touch);
      fireEvent.pointerUp(title, touch);
      fireEvent.mouseOver(title);
      fireEvent.mouseDown(title, { button: 0 });
      expect(screen.queryByRole("tooltip")).toBeNull();

      fireEvent.click(title);
      expect(rowInfo.activate).toHaveBeenCalledOnce();
      act(() => vi.advanceTimersByTime(LONG_PRESS_MS));
      expect(screen.queryByRole("tooltip")).toBeNull();

      fireEvent.pointerDown(reason, touch);
      act(() => {
        vi.advanceTimersByTime(LONG_PRESS_MS);
      });
      expect(screen.getByRole("tooltip")).toBeTruthy();

      fireEvent.pointerUp(reason, touch);
      fireEvent.click(reason);
      expect(rowInfo.activate).toHaveBeenCalledOnce();
      expect(screen.getByRole("tooltip")).toBeTruthy();
      fireEvent.pointerDown(document.body, touch);
      expect(screen.queryByRole("tooltip")).toBeNull();
    } finally {
      restoreViewport();
    }
  });

  test.each([
    ["warning", { state: "warning" }, "Warning"],
    ["needs_response rest", { state: "awaiting", ask_pending: false }, "Idle"],
    ["pending question", { state: "awaiting", ask_pending: true }, "Question waiting"],
    ["pending approval", { state: "active", approval_pending: true }, "Approval waiting"],
  ] as const)("the context panel preserves the %s status vocabulary", (_name, overrides, expected) => {
    render(<RailRow node={sessionRailNode(apiNode(overrides))} info={info()} actions={actions()} />);

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText(expected)).toBeTruthy();
  });

  // The shared About header carries the state as structured facts: the status
  // kind, the semantic tone, and one decorative dot. No status word is
  // asserted here - the vocabulary test above owns the copy.
  test.each([
    ["working", { state: "active" }, "working", "state", null],
    ["warning", { state: "warning" }, "needs-you", "state", "attention"],
    ["pending question", { state: "awaiting", ask_pending: true }, "needs-you", "state", "attention"],
    ["pending approval", { state: "active", approval_pending: true }, "needs-you", "state", "attention"],
    ["failure", { state: "errored" }, "failed", "failed", "danger"],
  ] as const)("the context panel carries the %s status structurally", (_name, overrides, dotState, statusKind, hue) => {
    render(<RailRow node={sessionRailNode(apiNode(overrides))} info={info()} actions={actions()} />);

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    const status = within(panel).getByTestId("rail-context-status");
    expect(status.getAttribute("data-status-kind")).toBe(statusKind);
    expect(status.getAttribute("data-hue")).toBe(hue);
    expect(status.querySelectorAll(`[data-state="${dotState}"][aria-hidden="true"]`)).toHaveLength(1);
  });

  test("the context panel agrees that a quiet dormant ended session has not started", () => {
    render(
      <RailRow node={sessionRailNode(apiNode({ state: "ended", dormant: true }))} info={info()} actions={actions()} />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Not started")).toBeTruthy();
  });

  test("the context panel age advances with the rail clock", () => {
    vi.useFakeTimers();
    try {
      const start = Date.parse("2026-01-01T00:00:00Z");
      vi.setSystemTime(start);
      render(
        <RailTickProvider>
          <RailRow
            node={sessionRailNode(apiNode({ updated_at: new Date(start - 1_000).toISOString() }))}
            info={info()}
            actions={actions()}
          />
        </RailTickProvider>,
      );

      fireEvent.mouseEnter(screen.getByText("Fix flaky test"));
      act(() => vi.advanceTimersByTime(300));
      const panel = screen.getByRole("tooltip");
      const updated = within(panel).getByTestId("session-details-updated");
      const initial = updated.textContent;
      act(() => vi.advanceTimersByTime(60_000));
      expect(updated.textContent).not.toBe(initial);
      expect(updated.textContent?.match(/\d+/g)).toEqual(["1"]);
    } finally {
      vi.useRealTimers();
    }
  });

  test("the session context panel identifies its pinned section", () => {
    render(<RailRow node={sessionRailNode(apiNode({ pin_section_id: "sec_1" }))} info={info()} actions={actions()} />);

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Pinned")).toBeTruthy();
    expect(within(panel).getByText("Client")).toBeTruthy();
  });

  test("a top-level cross-project duplicate keeps its pinned context", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ pin_section_id: "sec_1" }), { crossProjectTier: true })}
        info={info()}
        actions={actions()}
      />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByText("Pinned")).toBeTruthy();
    expect(within(panel).getByText("Client")).toBeTruthy();
  });

  test.each(["subagent", "fork"] as const)("the context panel hides a stale pin assignment on a nested %s", (kind) => {
    render(
      <RailRow node={sessionRailNode(apiNode({ kind, pin_section_id: "sec_1" }))} info={info()} actions={actions()} />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).queryByText("Pinned")).toBeNull();
    expect(within(panel).queryByText("Client")).toBeNull();
  });

  test("the context panel marks an offline host", () => {
    seedSources([
      { id: "local", label: "Local", kind: "local", online: true },
      { id: "buildbox", label: "buildbox", kind: "ssh", online: false },
    ]);
    connectionStore.setState({ state: "ready" });
    render(
      <RailRow
        node={sessionRailNode(apiNode({ ref: "buildbox:abc", host_id: "buildbox" }))}
        info={info()}
        actions={actions()}
      />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    // About's shared host value: the manifest label plus the offline marker.
    expect(within(panel).getByTestId("session-details-host").textContent).toContain("buildbox");
    expect(within(panel).getByTestId("session-details-host-state").getAttribute("data-online")).toBe("false");
  });

  test("the open context panel keeps an offline host during manifest revalidation", () => {
    const sources: NavigationManifest["sources"] = [
      { id: "local", label: "Local", kind: "local", online: true },
      { id: "buildbox", label: "buildbox", kind: "ssh", online: false },
    ];
    seedSources(sources);
    connectionStore.setState({ state: "ready" });
    render(
      <RailRow
        node={sessionRailNode(apiNode({ ref: "buildbox:abc", host_id: "buildbox" }))}
        info={info()}
        actions={actions()}
      />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByTestId("session-details-host-state").getAttribute("data-online")).toBe("false");

    act(() => seedSources(sources, { loading: true, stale: true }));
    expect(within(panel).getByTestId("session-details-host-state").getAttribute("data-online")).toBe("false");

    act(() =>
      seedSources([
        { id: "local", label: "Local", kind: "local", online: true },
        { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
      ]),
    );
    expect(within(panel).getByTestId("session-details-host").textContent).toContain("buildbox");
    expect(within(panel).queryByTestId("session-details-host-state")).toBeNull();
  });

  // The hover card speaks About's shared host contract: a hub that is its own
  // only host names no host at all, even while the connection is down.
  test("a single-host local session's hover card omits the host row while disconnected", () => {
    seedSources([{ id: "local", label: "Local", kind: "local", online: true }]);
    connectionStore.setState({ state: "reconnecting" });
    render(
      <RailRow
        node={sessionRailNode(apiNode({ ref: "local:a", host_id: "local" }))}
        info={info()}
        actions={actions()}
      />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByRole("region", { name: "Workspace" })).toBeTruthy();
    expect(within(panel).queryByTestId("session-details-host")).toBeNull();
  });

  // While the hub itself is unreachable every host reads offline, exactly as
  // the Overview About pane judges it.
  test("a remote session's hover card marks its host offline while the hub is disconnected", () => {
    seedSources([
      { id: "local", label: "Local", kind: "local", online: true },
      { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
    ]);
    connectionStore.setState({ state: "reconnecting" });
    render(
      <RailRow
        node={sessionRailNode(apiNode({ ref: "buildbox:abc", host_id: "buildbox" }))}
        info={info()}
        actions={actions()}
      />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByTestId("session-details-host").textContent).toContain("buildbox");
    expect(within(panel).getByTestId("session-details-host-state").getAttribute("data-online")).toBe("false");
  });

  test("a quiet session's hover card omits the Activity region", () => {
    render(<RailRow node={sessionRailNode(apiNode())} info={info()} actions={actions()} />);

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByRole("region", { name: "Summary" })).toBeTruthy();
    expect(within(panel).getByRole("region", { name: "Workspace" })).toBeTruthy();
    expect(within(panel).queryByRole("region", { name: "Activity" })).toBeNull();
  });

  test("the hover card names the session's model in the Session region", () => {
    const { unmount } = render(
      <RailRow node={sessionRailNode(apiNode({ model_name: "gemini-4-neon" }))} info={info()} actions={actions()} />,
    );

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    const sessionRegion = within(panel).getByRole("region", { name: "Session" });
    const model = within(sessionRegion).getByTestId("session-details-model");
    // The model is a Session-region definition whose value is the caller's
    // own label.
    expect(model.closest("dd")).toBeTruthy();
    expect(model.textContent).toBe("gemini-4-neon");
    unmount();

    render(<RailRow node={sessionRailNode(apiNode())} info={info()} actions={actions()} />);
    const quietPanel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(quietPanel).queryByTestId("session-details-model")).toBeNull();
  });

  test("a truncated title stays recoverable from the context panel", () => {
    const title = "It looks like a lot of the sidebar rows are truncating their titles";
    render(<RailRow node={sessionRailNode(apiNode({ title }))} info={info()} actions={actions()} />);

    const panel = hoverForTooltip(screen.getByText(title));
    expect(within(panel).getByText(title)).toBeTruthy();
  });
});

function detailedThread(
  ref: string,
  notes: { humanNote?: string; agentNote?: string; sharedNotes?: boolean } = {},
): ThreadReadResponse {
  const read = activityDetailsThread(ref);
  return {
    thread: {
      ...read.thread,
      gitInfo: { ...read.thread.gitInfo, originUrl: "git@github.com:source-owner/session-repo.git" },
      evener: {
        ...read.thread.evener,
        capabilities: { ...read.thread.evener.capabilities, sharedNotes: notes.sharedNotes ?? true },
        humanNote: notes.humanNote ?? "ship the rail change\nthen the card",
        agentNote: notes.agentNote ?? "bold titles landed",
        goal: { objective: "Ship the session hover card", status: "active", iterations: 1 },
        manager: true,
        reasoningEffort: "high",
        reasoningEffortLevels: ["low", "high"],
        supportsReasoning: true,
      },
    },
  };
}

describe("session context card rail fields", () => {
  test("the hover card lists task progress and the task in progress from rail data", () => {
    renderRow({
      tasks: { total: 7, done: 3, cancelled: 1, current_id: 5, current: "Fix the settle/drain race" },
    });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    const activity = within(panel).getByRole("region", { name: "Activity" });
    expect(within(activity).getByTestId("rail-context-tasks").textContent).toBe("4 / 7");
    expect(within(activity).getByTestId("rail-context-current-task").textContent).toBe(
      "Task 5 of 7 · Fix the settle/drain race",
    );
  });

  test.each([
    [
      "a pending question",
      { state: "awaiting", ask_pending: true, question: { text: "Which branch?", count: 1 } },
      "Which branch?",
    ],
    [
      "a pending approval with a target",
      { state: "active", approval_pending: true, approval_tool: "write", approval_target: "/etc/hosts" },
      "write: /etc/hosts",
    ],
    [
      "a pending approval without a target",
      { state: "active", approval_pending: true, approval_tool: "write" },
      "write",
    ],
    ["a failure", { state: "errored", failure: { title: "Settle/drain race" } }, "Settle/drain race"],
    [
      "an idle session's last message",
      { state: "idle", last_message: "Waiting on the drain fix" },
      "Waiting on the drain fix",
    ],
  ] as const)("the header detail reports %s", (_name, overrides, expected) => {
    renderRow(overrides);

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByTestId("rail-context-detail").textContent).toBe(expected);
  });

  test("a working session's last message stays out of the header detail", () => {
    renderRow({ state: "active", last_message: "Waiting on the drain fix" });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).queryByTestId("rail-context-detail")).toBeNull();
  });

  test("the card preserves identity and timing from rail data alone", () => {
    const createdAt = "2026-09-12T19:00:00Z";
    const session = renderRow({ created_at: createdAt });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    const sessionRegion = within(panel).getByRole("region", { name: "Session" });
    expect(within(sessionRegion).getByTestId("session-details-id").textContent).toBe(session.session_id);
    const started = within(panel).getByTestId("session-details-created");
    expect(started.textContent).toBe(new Date(createdAt).toLocaleString());
    expect(started.closest("section")).not.toBe(sessionRegion);
  });
});

function threadReadParams(client: FakeClient): unknown[] {
  return client.calls.filter((call) => call.method === "thread/read").map((call) => call.params);
}

function metadataReadParams(client: FakeClient): unknown[] {
  return client.calls.filter((call) => call.method === "evener/thread/metadata/read").map((call) => call.params);
}

// A Manager row marks its role beside the title without turning the row into a
// different anatomy. The mark is the shared Chip's quiet state variant, and the
// space text node before it keeps the treeitem's accessible name from running
// the title and the role together.
describe("manager role rows", () => {
  function renderTreeRow(session: RailSession) {
    render(
      <Tree
        nodes={[sessionRailNode(session)]}
        onToggle={() => {}}
        onActivate={() => {}}
        renderRow={(candidate, rowInfo) => <RailRow node={candidate} info={rowInfo} actions={actions()} />}
      />,
    );
  }

  test("a Compact Manager row marks its role beside the title", () => {
    renderTreeRow(apiNode({ manager: true }));
    const badge = screen.getByTestId("rail-row-manager-badge");
    expect(badge.getAttribute("data-kind")).toBe("manager");
    expect(badge.textContent).toBe("Manager");
    expect(badge.closest(`.${railStyles.titleLine}`)).not.toBeNull();
    expect(accessibleName(screen.getByRole("treeitem"))).toContain("Fix flaky test Manager");
  });

  test("an ordinary session row shows no Manager badge", () => {
    renderTreeRow(apiNode());
    expect(screen.queryByTestId("rail-row-manager-badge")).toBeNull();
  });

  test("a flat Manager row marks its role beside the title", () => {
    render(
      <RailFlatContext.Provider value={true}>
        <RailRow node={sessionRailNode(apiNode({ manager: true }))} info={info()} actions={actions()} />
      </RailFlatContext.Provider>,
    );
    const badge = screen.getByTestId("rail-row-manager-badge");
    expect(badge.textContent).toBe("Manager");
    expect(badge.closest(`.${railStyles.titleLine}`)).not.toBeNull();
  });

  test("a Manager row in a Live band marks its role beside the title", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ manager: true }), {
          live: "working",
          liveHost: { label: "Local", online: true },
        })}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.getByTestId("rail-row-manager-badge").textContent).toBe("Manager");
  });

  test("a rail Manager role reaches the card without waiting for a metadata read", () => {
    const client = new FakeClient();
    connectionStore.setState({ state: "ready", client });
    renderRow({ manager: true });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    const sessionRegion = within(panel).getByRole("region", { name: "Session" });
    expect(within(sessionRegion).getByTestId("session-details-manager").closest("dd")).toBeTruthy();
    // No metadata read has resolved, so the row above came from the rail
    // summary rather than the hydrated thread.
    expect(outlineSessionForTests("local:a")).toBeUndefined();
    expect(threadsStore.getState().threads.has("local:a")).toBe(false);
  });

  test("a short viewport still states the Manager role", () => {
    const restoreViewport = installMobileViewport([SHORT_VIEWPORT_QUERY]);
    try {
      renderRow({ manager: true });
      const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
      const sessionRegion = within(panel).getByRole("region", { name: "Session" });
      expect(within(sessionRegion).getByTestId("session-details-manager").closest("dd")).toBeTruthy();
    } finally {
      restoreViewport();
    }
  });
});

describe("session context card hydration", () => {
  const switchedCheckout = { head: "release/current", originUrl: "https://github.com/source-owner/session-repo.git" };

  test("hovering an unopened session reads metadata via evener/thread/metadata/read without subscribing or touching threadsStore", async () => {
    const ref = "local:a";
    const client = new FakeClient();
    // One note preview keeps the full usage rows this test reads.
    client.on("evener/thread/metadata/read", ({ ref: readRef }) => detailedThread(readRef, { agentNote: "" }));
    client.on("evener/git/head", () => switchedCheckout);
    connectionStore.setState({ state: "ready", client });
    renderRow({ tasks: { total: 2, done: 1 } });

    expect(outlineSessionForTests(ref)).toBeUndefined();
    const button = screen.getByRole("button", { name: "Fix flaky test" });
    const panel = hoverForTooltip(button);

    await waitFor(() =>
      expect(within(panel).getByTestId("session-details-goal").textContent).toBe("Ship the session hover card"),
    );
    const usage = within(panel).getByRole("region", { name: "Usage" });
    const tasks = within(panel).getByTestId("rail-context-tasks");
    expect(tasks.compareDocumentPosition(usage) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    const work = within(panel).getByTestId("session-details-work-time");
    expect(work.closest("section")).toBe(within(panel).getByTestId("session-details-created").closest("section"));
    expect(work.closest("section")).toBe(within(panel).getByTestId("session-details-updated").closest("section"));
    expect(within(usage).getByTestId("session-details-context")).toBeTruthy();
    expect(within(usage).getByTestId("session-details-cost").textContent).toBe("~$1.00");
    expect(within(usage).getByTestId("session-details-tokens")).toBeTruthy();
    const workspace = within(panel).getByRole("region", { name: "Workspace" });
    expect(within(workspace).getByTestId("session-details-cwd").textContent).toBe("/work/session");
    const repo = within(workspace).getByTestId("session-details-repo");
    const branch = within(workspace).getByTestId("session-details-branch");
    expect(repo.textContent).toBe("source-owner/session-repo");
    await waitFor(() => expect(branch.textContent).toBe(switchedCheckout.head));
    expect(workspace.querySelector("dd")).toBe(repo.closest("dd"));
    expect(repo.closest("dd")?.parentElement?.nextElementSibling).toBe(branch.closest("dd")?.parentElement);
    expect(client.calls.filter((call) => call.method === "evener/git/head").map((call) => call.params)).toEqual([
      { cwd: "/work/session", includeOrigin: true },
    ]);
    const sessionRegion = within(panel).getByRole("region", { name: "Session" });
    expect(within(sessionRegion).getByTestId("session-details-model").textContent).toContain("anthropic/claude-sonnet");
    expect(within(sessionRegion).getByTestId("session-details-effort").textContent).toBe("high");
    expect(within(sessionRegion).getByTestId("session-details-manager").closest("dd")).toBeTruthy();

    expect(metadataReadParams(client)).toEqual([{ ref }]);
    expect(threadReadParams(client)).toHaveLength(0);
    expect(client.calls.some((call) => call.method === "thread/unsubscribe")).toBe(false);
    expect(threadsStore.getState().watchedThreads.has(ref)).toBe(false);
    expect(outlineSessionForTests(ref)).toBeUndefined();

    fireEvent.mouseLeave(button);
  });

  test("opening a row menu dialog spends no metadata read until closed and hovered", async () => {
    const ref = "local:a";
    const client = new FakeClient();
    client.on("evener/thread/metadata/read", ({ ref: readRef }) => detailedThread(readRef));
    connectionStore.setState({ state: "ready", client });
    renderRow({ rename: true });

    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Rename" }));
    const dialog = screen.getByRole("dialog");
    expect(screen.queryByRole("tooltip")).toBeNull();
    expect(metadataReadParams(client)).toHaveLength(0);

    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    await waitFor(() =>
      expect(within(panel).getByTestId("session-details-goal").textContent).toBe("Ship the session hover card"),
    );
    expect(metadataReadParams(client)).toEqual([{ ref }]);
  });

  test("a local card pairs its rail branch with a matching checkout without subscribing", async () => {
    const ref = "local:a";
    const read = detailedThread(ref);
    delete read.thread.gitInfo;
    const client = new FakeClient();
    client.on("evener/thread/metadata/read", () => read);
    client.on("evener/git/head", ({ includeOrigin }) => ({
      head: "branch-on-rail",
      originUrl: includeOrigin ? "git@github.com:actual/project.git" : undefined,
    }));
    connectionStore.setState({ state: "ready", client });
    renderRow({ branch: "branch-on-rail", project: "rail-project" });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    await waitFor(() => expect(within(panel).getByTestId("session-details-repo").textContent).toBe("actual/project"));
    expect(within(panel).getByTestId("session-details-branch").textContent).toBe("branch-on-rail");
    expect(threadReadParams(client)).toHaveLength(0);
  });

  test("a replacement client never probes the directory from the previous hub's preview", async () => {
    const first = new FakeClient();
    first.on("evener/thread/metadata/read", ({ ref }) =>
      activityDetailsThread(ref, { cwd: "/first-hub-only", gitInfo: { branch: "main" } }),
    );
    first.on("evener/git/head", () => ({ head: "main", originUrl: "git@github.com:first/repo.git" }));
    connectionStore.setState({ state: "ready", client: first });
    renderRow();
    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    await waitFor(() => expect(within(panel).getByTestId("session-details-repo").textContent).toBe("first/repo"));

    const replacementHead = "replacement-hub-head";
    const next = new FakeClient();
    next.on("evener/thread/metadata/read", ({ ref }) => detailedThread(ref));
    next.on("evener/git/head", () => ({
      head: replacementHead,
      originUrl: "git@github.com:source-owner/session-repo.git",
    }));
    act(() => connectionStore.setState({ state: "ready", client: next }));
    await waitFor(() =>
      expect(within(panel).getByTestId("session-details-repo").textContent).toBe("source-owner/session-repo"),
    );
    // The metadata supplies the repo alone; the Branch row changes only once the
    // replacement client's own probe answers, so wait for that answer before
    // judging which directory the client asked about.
    await waitFor(() => expect(within(panel).getByTestId("session-details-branch").textContent).toBe(replacementHead));
    expect(next.calls.filter((call) => call.method === "evener/git/head").map((call) => call.params)).toEqual([
      { cwd: "/work/session", includeOrigin: true },
    ]);
  });

  test("a session already open in a pane renders its Goal, Usage, Directory, effort, and Role without a thread read", async () => {
    const ref = "local:a";
    const client = new FakeClient();
    client.on("evener/git/head", () => switchedCheckout);
    connectionStore.setState({ state: "ready", client });
    threadsStore.setState({
      threads: new Map([[ref, hydrateThread(detailedThread(ref, { agentNote: "" }), ref, Date.now())]]),
    });
    renderRow({ tasks: { total: 2, done: 1 } });

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(panel).getByTestId("session-details-goal").textContent).toBe("Ship the session hover card");
    const usage = within(panel).getByRole("region", { name: "Usage" });
    expect(within(usage).getByTestId("session-details-context")).toBeTruthy();
    expect(within(usage).getByTestId("session-details-cost").textContent).toBe("~$1.00");
    expect(within(usage).getByTestId("session-details-tokens")).toBeTruthy();
    const workspace = within(panel).getByRole("region", { name: "Workspace" });
    await within(workspace).findByText(switchedCheckout.head);
    expect(within(workspace).getByTestId("session-details-cwd").textContent).toBe("/work/session");
    const sessionRegion = within(panel).getByRole("region", { name: "Session" });
    expect(within(sessionRegion).getByTestId("session-details-model").textContent).toContain("anthropic/claude-sonnet");
    expect(within(sessionRegion).getByTestId("session-details-effort").textContent).toBe("high");
    expect(within(sessionRegion).getByTestId("session-details-manager").closest("dd")).toBeTruthy();
    expect(metadataReadParams(client)).toHaveLength(0);
    expect(threadReadParams(client)).toHaveLength(0);
  });

  test("a session already watched in threadsStore renders its Goal and Usage without a thread read", async () => {
    const ref = "local:a";
    const client = new FakeClient();
    client.on("evener/git/head", () => switchedCheckout);
    connectionStore.setState({ state: "ready", client });
    threadsStore.setState({ watchedThreads: new Map([[ref, hydrateThread(detailedThread(ref), ref, Date.now())]]) });
    renderRow();

    const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
    await within(panel).findByText(switchedCheckout.head);
    expect(within(panel).getByTestId("session-details-goal").textContent).toBe("Ship the session hover card");
    expect(within(panel).getByRole("region", { name: "Usage" })).toBeTruthy();
    expect(metadataReadParams(client)).toHaveLength(0);
    expect(threadReadParams(client)).toHaveLength(0);
  });

  test("offline sessions, offline remote hosts, and non-ready connections skip the metadata read", () => {
    const client = new FakeClient();
    connectionStore.setState({ state: "ready", client });
    renderRow({
      offline: true,
      branch: "branch-on-rail",
      project: "rail-project",
      tasks: { total: 3, done: 1, current: "Drain the queue", current_id: 2 },
    });
    const offlinePanel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(offlinePanel).getByTestId("rail-context-tasks").textContent).toBe("1 / 3");
    expect(within(offlinePanel).queryByTestId("session-details-goal")).toBeNull();
    expect(within(offlinePanel).getByTestId("session-details-branch").textContent).toBe("branch-on-rail");
    const unavailable = within(offlinePanel).getByTestId("session-details-repo").textContent;
    expect(unavailable?.trim()).toBeTruthy();
    expect(unavailable).not.toBe("rail-project");
    cleanup();

    seedSources([
      { id: "local", label: "Local", kind: "local", online: true },
      { id: "buildbox", label: "buildbox", kind: "ssh", online: false },
    ]);
    const remoteView = render(
      <RailRow
        node={sessionRailNode(apiNode({ ref: "buildbox:abc", host_id: "buildbox", tasks: { total: 2, done: 1 } }))}
        info={info()}
        actions={actions()}
      />,
    );
    const remotePanel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(remotePanel).getByTestId("session-details-host-state").getAttribute("data-online")).toBe("false");
    expect(within(remotePanel).queryByTestId("session-details-goal")).toBeNull();
    remoteView.unmount();

    connectionStore.setState({ state: "reconnecting", client });
    renderRow({ tasks: { total: 2, done: 1 } });
    const reconnectingPanel = hoverForTooltip(screen.getByText("Fix flaky test"));
    expect(within(reconnectingPanel).getByTestId("rail-context-tasks").textContent).toBe("1 / 2");
    expect(within(reconnectingPanel).queryByTestId("session-details-goal")).toBeNull();

    expect(metadataReadParams(client)).toHaveLength(0);
    expect(threadReadParams(client)).toHaveLength(0);
    expect(
      client.calls.some((call) => call.method === "evener/git/head" || call.method === "evener/host/request"),
    ).toBe(false);
  });

  test("a rejected metadata read degrades silently and keeps instant rail fields", async () => {
    const client = new FakeClient();
    connectionStore.setState({ state: "ready", client });
    renderRow({ tasks: { total: 3, done: 1 } });
    const errors = vi.spyOn(console, "error");
    const warnings = vi.spyOn(console, "warn");
    try {
      const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
      await waitFor(() => expect(metadataReadParams(client)).toHaveLength(1));
      expect(within(panel).getByTestId("rail-context-tasks").textContent).toBe("1 / 3");
      expect(errors).not.toHaveBeenCalled();
      expect(warnings).not.toHaveBeenCalled();
    } finally {
      errors.mockRestore();
      warnings.mockRestore();
    }
  });

  test.each([
    ["local", true, "ready"],
    ["remote", false, "ready"],
    ["local", false, "reconnecting"],
  ] as const)(
    "a retained cwd on %s (offline %s, connection %s) cannot supply another checkout's repo",
    (host, offline, state) => {
      const ref = `${host}:a`;
      const read = detailedThread(ref);
      delete read.thread.gitInfo;
      const client = new FakeClient();
      connectionStore.setState({ state, client });
      threadsStore.setState({ threads: new Map([[ref, hydrateThread(read, ref, Date.now())]]) });
      renderRow({ ref, host_id: host, offline, branch: "on-rail" });

      const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
      expect(within(panel).getByTestId("session-details-branch").textContent).toBe("on-rail");
      expect(within(panel).getByTestId("session-details-repo").textContent?.trim()).toBeTruthy();
      expect(client.calls).toHaveLength(0);
    },
  );

  test("a short viewport keeps an enriched card to primary facts while Overview About keeps full accounting", () => {
    const restoreViewport = installMobileViewport([SHORT_VIEWPORT_QUERY]);
    try {
      const ref = "local:a";
      threadsStore.setState({ threads: new Map([[ref, hydrateThread(detailedThread(ref), ref, Date.now())]]) });
      renderRow({
        project: "prime-radiant",
        pin_section_id: "sec_1",
        updated_at: minutesAgo(3),
        tasks: { total: 4, done: 2, current_id: 3, current: "Keep hover card inside 500px" },
      });

      const panel = hoverForTooltip(screen.getByRole("button", { name: "Fix flaky test" }));
      expect(within(panel).getByTestId("session-details-goal").textContent).toBe("Ship the session hover card");
      expect(within(panel).getByTestId("rail-context-status")).toBeTruthy();
      expect(within(panel).getByTestId("session-details-context")).toBeTruthy();
      expect(within(panel).getByTestId("rail-context-tasks").textContent).toBe("2 / 4");
      expect(within(panel).getByTestId("rail-context-current-task").textContent).toContain(
        "Keep hover card inside 500px",
      );
      expect(within(panel).getByTestId("session-details-model").textContent).toContain("anthropic/claude-sonnet");
      expect(within(panel).getByTestId("session-details-effort").textContent).toBe("high");
      expect(within(panel).getByTestId("session-details-updated").textContent?.match(/\d+/g)).toEqual(["3"]);
      expect(within(panel).getByRole("region", { name: "Notes" })).toBeTruthy();

      // Workspace identity and pin placement are machine details: they drop at
      // the short rung with the rest of the family, while the title, state,
      // goal, notes, and Updated stay in the card.
      expect(within(panel).queryByText("prime-radiant")).toBeNull();
      expect(within(panel).queryByText("Pinned")).toBeNull();
      expect(within(panel).queryByTestId("session-details-repo")).toBeNull();
      expect(within(panel).queryByTestId("session-details-branch")).toBeNull();
      // Secondary accounting and deep identity stay in Overview About on short viewports.
      expect(within(panel).queryByTestId("session-details-cost")).toBeNull();
      expect(within(panel).queryByTestId("session-details-tokens")).toBeNull();
      expect(within(panel).queryByTestId("session-details-cwd")).toBeNull();
      expect(within(panel).queryByTestId("session-details-id")).toBeNull();
      // The role is a primary fact: a short desktop card keeps it even though
      // the deep session identity beside it drops.
      expect(within(panel).getByTestId("session-details-manager").closest("dd")).toBeTruthy();
      expect(within(panel).queryByTestId("session-details-created")).toBeNull();
      expect(within(panel).queryByTestId("session-details-work-time")).toBeNull();
    } finally {
      restoreViewport();
    }
  });

  test("a landscape phone viewport keeps an enriched card to title, status, context ring, and core facts", () => {
    const restoreViewport = installMobileViewport([SHORT_VIEWPORT_QUERY, TIGHT_VIEWPORT_QUERY, MOBILE_QUERY]);
    try {
      const ref = "local:a";
      threadsStore.setState({ threads: new Map([[ref, hydrateThread(detailedThread(ref), ref, Date.now())]]) });
      renderRow({
        state: "active",
        project: "prime-radiant",
        pin_section_id: "sec_1",
        updated_at: minutesAgo(3),
        running_job_count: 1,
        running_job_intent: "Running short-viewport browser checks",
        watch_count: 2,
        armed_watch_count: 1,
        subagents: { running: 1, failed: 1, done: 4 },
        tasks: { total: 7, done: 3, current_id: 4, current: "Verify landscape phone bounds" },
      });

      const panel = hoverForTooltip(screen.getByRole("button", { name: "Fix flaky test" }));
      expect(within(panel).getByText("Fix flaky test")).toBeTruthy();
      expect(within(panel).getByTestId("session-details-context")).toBeTruthy();
      expect(within(panel).getByTestId("rail-context-status")).toBeTruthy();
      expect(within(panel).getByTestId("session-details-branch").textContent).toBe("feature/overview");
      expect(within(panel).getByTestId("session-details-repo").textContent).toBe("source-owner/session-repo");
      expect(within(panel).getByTestId("session-details-model").textContent).toContain("anthropic/claude-sonnet");
      expect(within(panel).getByTestId("session-details-effort").textContent).toBe("high");
      expect(within(panel).getByTestId("session-details-updated").textContent?.match(/\d+/g)).toEqual(["3"]);

      // Goal, Activity grid, project and pin placement, and deep accounting
      // stay in Overview About on tight viewports so full titles remain
      // unclipped; Branch stays in the card.
      expect(within(panel).queryByText("prime-radiant")).toBeNull();
      expect(within(panel).queryByText("Pinned")).toBeNull();
      expect(within(panel).queryByTestId("session-details-goal")).toBeNull();
      expect(within(panel).queryByTestId("rail-context-detail")).toBeNull();
      expect(within(panel).queryByTestId("rail-context-jobs")).toBeNull();
      expect(within(panel).queryByTestId("rail-context-tasks")).toBeNull();
      expect(within(panel).queryByTestId("rail-context-current-task")).toBeNull();
      expect(within(panel).queryByRole("region", { name: "Notes" })).toBeNull();
      expect(within(panel).queryByTestId("session-details-cost")).toBeNull();
      expect(within(panel).queryByTestId("session-details-cwd")).toBeNull();
      expect(within(panel).queryByTestId("session-details-id")).toBeNull();
      expect(within(panel).queryByTestId("session-details-manager")).toBeNull();
    } finally {
      restoreViewport();
    }
  });

  test("a short phone drawer keeps the workspace and pin rows a short desktop card trims", () => {
    const restoreViewport = installMobileViewport([SHORT_VIEWPORT_QUERY, MOBILE_QUERY]);
    try {
      const ref = "local:a";
      threadsStore.setState({ threads: new Map([[ref, hydrateThread(detailedThread(ref), ref, Date.now())]]) });
      renderRow({ project: "prime-radiant", pin_section_id: "sec_1", updated_at: minutesAgo(3) });

      const panel = hoverForTooltip(screen.getByRole("button", { name: "Fix flaky test" }));
      // A phone drawer is short at its normal shape, so its card keeps the
      // workspace facts and pin placement a short desktop card drops for room.
      expect(within(panel).getByTestId("session-details-repo").textContent).toBe("source-owner/session-repo");
      expect(within(panel).getByTestId("session-details-branch").textContent).toBe("feature/overview");
      expect(within(panel).getByText("prime-radiant")).toBeTruthy();
      expect(within(panel).getByText("Client")).toBeTruthy();
    } finally {
      restoreViewport();
    }
  });

  test("a short desktop card with no note preview keeps the project, pinned, and branch rows", () => {
    const restoreViewport = installMobileViewport([SHORT_VIEWPORT_QUERY]);
    try {
      const ref = "local:a";
      threadsStore.setState({
        threads: new Map([
          [ref, hydrateThread(detailedThread(ref, { humanNote: "", agentNote: "" }), ref, Date.now())],
        ]),
      });
      renderRow({ project: "prime-radiant", pin_section_id: "sec_1", updated_at: minutesAgo(3) });

      const panel = hoverForTooltip(screen.getByRole("button", { name: "Fix flaky test" }));
      // With nothing to preview, the card keeps the project-location rows.
      expect(within(panel).getByTestId("session-details-repo").textContent).toBe("source-owner/session-repo");
      expect(within(panel).getByTestId("session-details-branch").textContent).toBe("feature/overview");
      expect(within(panel).getByText("prime-radiant")).toBeTruthy();
      expect(within(panel).getByText("Client")).toBeTruthy();
      expect(within(panel).queryByRole("region", { name: "Notes" })).toBeNull();
    } finally {
      restoreViewport();
    }
  });

  test("a tight desktop card keeps its branch row", () => {
    const restoreViewport = installMobileViewport([SHORT_VIEWPORT_QUERY, TIGHT_VIEWPORT_QUERY]);
    try {
      const ref = "local:a";
      threadsStore.setState({
        threads: new Map([
          [ref, hydrateThread(detailedThread(ref, { humanNote: "", agentNote: "" }), ref, Date.now())],
        ]),
      });
      renderRow({ project: "prime-radiant", pin_section_id: "sec_1", updated_at: minutesAgo(3) });

      const panel = hoverForTooltip(screen.getByRole("button", { name: "Fix flaky test" }));
      // The very-short card trades goal, detail and progress for room while
      // keeping the Git pair.
      expect(within(panel).getByTestId("session-details-repo").textContent).toBe("source-owner/session-repo");
      expect(within(panel).getByTestId("session-details-branch").textContent).toBe("feature/overview");
      expect(within(panel).queryByText("prime-radiant")).toBeNull();
      expect(within(panel).queryByText("Pinned")).toBeNull();
    } finally {
      restoreViewport();
    }
  });
});

describe("session context card notes", () => {
  async function hoverHydratedCard(thread: (ref: string) => ThreadReadResponse) {
    const client = new FakeClient();
    client.on("evener/thread/metadata/read", ({ ref }) => thread(ref));
    connectionStore.setState({ state: "ready", client });
    renderRow();
    const panel = hoverForTooltip(screen.getByRole("button", { name: "Fix flaky test" }));
    await waitFor(() => expect(within(panel).getByTestId("session-details-goal")).toBeTruthy());
    return panel;
  }

  test("the hover card lists the human and agent notes", async () => {
    const panel = await hoverHydratedCard((ref) => detailedThread(ref));

    const notes = within(panel).getByRole("region", { name: "Notes" });
    const humanNote = within(notes).getByTestId("rail-context-human-note");
    expect(humanNote.textContent).toContain("ship the rail change");
    expect(humanNote.textContent).toContain("then the card");
    expect(within(notes).getByTestId("rail-context-agent-note").textContent).toContain("bold titles landed");
  });

  test("a session without the shared-notes capability shows no notes group", async () => {
    const panel = await hoverHydratedCard((ref) => detailedThread(ref, { sharedNotes: false }));

    expect(within(panel).queryByRole("region", { name: "Notes" })).toBeNull();
  });

  test("blank notes drop the group", async () => {
    const panel = await hoverHydratedCard((ref) => detailedThread(ref, { humanNote: "  \n", agentNote: "\t " }));

    expect(within(panel).queryByRole("region", { name: "Notes" })).toBeNull();
  });

  test("an agent-only note renders one row", async () => {
    const panel = await hoverHydratedCard((ref) => detailedThread(ref, { humanNote: "" }));

    const notes = within(panel).getByRole("region", { name: "Notes" });
    expect(within(notes).getByTestId("rail-context-agent-note")).toBeTruthy();
    expect(within(notes).queryByTestId("rail-context-human-note")).toBeNull();
  });

  test("both note previews compact the usage group to its summary line", async () => {
    const panel = await hoverHydratedCard((ref) => detailedThread(ref));

    // Two previews are the card's densest addition, so the usage group drops
    // its full metric rows and keeps the context line.
    const usage = within(panel).getByRole("region", { name: "Usage" });
    expect(within(usage).getByTestId("session-details-context")).toBeTruthy();
    expect(within(usage).queryByTestId("session-details-cost")).toBeNull();
    expect(within(usage).queryByTestId("session-details-tokens")).toBeNull();
    expect(within(usage).queryByTestId("session-details-work-time")).toBeNull();
    expect(within(usage).queryByTestId("session-details-failed-tool-calls")).toBeNull();
    expect(within(usage).queryByTestId("session-details-queue")).toBeNull();
  });

  test("a single note preview leaves the full usage rows in the card", async () => {
    const panel = await hoverHydratedCard((ref) => detailedThread(ref, { agentNote: "" }));

    const usage = within(panel).getByRole("region", { name: "Usage" });
    expect(within(usage).getByTestId("session-details-cost").textContent).toBe("~$1.00");
    expect(within(usage).getByTestId("session-details-tokens")).toBeTruthy();
  });
});

describe("watchGloss", () => {
  test.each([
    ["every", 600, "every 10m · armed"],
    ["after", 90, "after 1m30s · armed"],
    ["progress", 30, "every 30s · armed"],
  ] as const)("renders a %s cadence as %s", (kind, seconds, expected) => {
    expect(watchGloss(watchSummary({ cadence: [{ kind, seconds }] }))).toBe(expected);
  });

  test("an output watch reads 'on output', not 'every'", () => {
    expect(watchGloss(watchSummary({ cadence: [{ kind: "output" }] }))).toBe("on output · armed");
  });

  test("an event watch reads 'on events'", () => {
    expect(watchGloss(watchSummary({ cadence: [{ kind: "events" }], events: ["turn_complete"] }))).toBe(
      "on events · armed",
    );
  });

  // The events cadence carries the fire-every-Nth count and the filter in the
  // model-facing prose summary's vocabulary, so a throttled or filtered event
  // watch no longer reads identically to one that fires on every match.
  test("an event watch names its count and filter", () => {
    expect(watchCadenceLabel({ kind: "events", every: 3, filter: "tool_name=Bash, status=error" })).toBe(
      "on events every 3 where tool_name=Bash, status=error",
    );
    expect(watchCadenceLabel({ kind: "events", every: 3 })).toBe("on events every 3");
    expect(watchCadenceLabel({ kind: "events", filter: "tool_name=Bash" })).toBe("on events where tool_name=Bash");
  });

  // An absent count or filter - the old-server case and most watches - must
  // leave the label byte-identical to before the fields existed.
  test("an event watch with no count or filter stays byte-identical", () => {
    expect(watchCadenceLabel({ kind: "events" })).toBe("on events");
    expect(watchCadenceLabel({ kind: "events", every: 0, filter: "" })).toBe("on events");
    expect(watchCadenceLabel({ kind: "events", every: 0, filter: "   " })).toBe("on events");
  });

  test("combines every trigger source the wire sent, in order", () => {
    expect(
      watchGloss(
        watchSummary({
          cadence: [{ kind: "output" }, { kind: "every", seconds: 600 }, { kind: "events" }],
          events: ["turn_complete"],
        }),
      ),
    ).toBe("on output · every 10m · on events · armed");
  });

  // A one-shot that already fired but is still registered until its durable
  // teardown lands (firedPendingEnd) is in the list but no longer armed.
  test.each([
    ["after", 90],
    ["output", undefined],
  ] as const)("a watch that is no longer active reads as not armed (%s)", (kind, seconds) => {
    const watch = watchSummary({ active: false, cadence: [{ kind, seconds }] });
    expect(watchGloss(watch)).toMatch(/not armed$/);
    expect(watchGloss(watch)).not.toMatch(/· armed$/);
  });

  test("a watch with no cadence at all still says whether it is armed", () => {
    expect(watchGloss(watchSummary({ cadence: [] }))).toBe("armed");
  });

  test("a periodless cadence still names its kind instead of rendering nothing", () => {
    expect(watchCadenceLabel({ kind: "every" })).toBe("every");
    expect(watchDurationLabel(undefined)).toBe("");
    expect(watchGloss(watchSummary({ cadence: [{ kind: "every" }] }))).toBe("every · armed");
  });
});

describe("loading row", () => {
  test("renders a non-interactive loading indicator", () => {
    render(<RailRow node={loadingRailNode()} info={info()} actions={actions()} />);
    expect(screen.queryByRole("button")).toBeNull();
  });

  test("announces itself once as Loading, like the top-level Skeleton", () => {
    render(<RailRow node={loadingRailNode()} info={info()} actions={actions()} />);
    expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
  });
});

describe("project row retry", () => {
  test("retries from the keyboard without activating the row", async () => {
    const retry = vi.fn();
    const rowInfo = info();
    render(
      <RailRow
        node={{ ...projectRailNode(apiProject()), resourceError: "load failed", retry }}
        info={rowInfo}
        actions={actions()}
      />,
    );
    const button = screen.getByRole("button", { name: "Retry" });
    expect(button.tabIndex).toBe(0);
    const user = userEvent.setup();
    await user.tab();
    expect(document.activeElement).toBe(button);
    await user.keyboard("{Enter}");
    expect(retry).toHaveBeenCalledTimes(1);
    expect(rowInfo.activate).not.toHaveBeenCalled();
  });
});

describe("overflow row", () => {
  test("says how many rows the server capped away", () => {
    render(<RailRow node={overflowRailNode(12)} info={info()} actions={actions()} />);
    expect(screen.getByText("+12 older")).toBeTruthy();
  });

  // Nothing to open and nothing to act on: the rows it counts were never sent
  // to the client, so a chevron or a menu would both be lies.
  test("offers nothing to click", () => {
    render(<RailRow node={overflowRailNode(3)} info={info({ hasChildren: false })} actions={actions()} />);
    expect(screen.queryByRole("button")).toBeNull();
  });

  // A row that renders away from its list has no fold above it to say which
  // rows it speaks for, so it names them itself. The copy inside a band keeps
  // the compact label: the band's fold already supplies that context. The
  // treeitem's accessible name is its content, so this is the name a screen
  // reader hears.
  test("names the list it pages only when it renders away from it", () => {
    const rowName = (node: OverflowRailNode) => {
      render(
        <Tree
          nodes={[node]}
          onToggle={() => {}}
          onActivate={() => {}}
          renderRow={(candidate, rowInfo) => <RailRow node={candidate} info={rowInfo} actions={actions()} />}
        />,
      );
      const name = accessibleName(screen.getByRole("treeitem"));
      cleanup();
      return name;
    };
    const scoped = rowName({ ...overflowRailNode(4), scope: "needsYou" });
    const compact = rowName(overflowRailNode(4));
    expect(scoped).not.toBe(compact);
    expect(scoped).toContain(compact);
  });
});

describe("row alignment", () => {
  // The outdented-status contract the whole list's alignment rests on:
  // .railRow reserves the leading padding and .signal's negative margin
  // cancels its 8px width plus the title line's gap.
  test("the row reserves the dot's outdent padding", () => {
    expect(topRuleBlock(RAIL_CSS, ".railRow")).toMatch(/padding-left:\s*14px;/);
  });

  test("the signal dot outdents by exactly its own advance", () => {
    expect(topRuleBlock(RAIL_CSS, ".signal")).toMatch(/width:\s*8px;[^}]*margin-left:\s*-12px;/);
  });

  test("the title button reset preserves the rail label's explicit UI font size", () => {
    const buttonReset = topRuleBlock(RAIL_CSS, ".sessionTitleButton");
    expect(buttonReset).toContain("font-family: inherit");
    expect(buttonReset).not.toMatch(/(?:^|\s)font:\s*inherit/);
  });

  test("the title's block presentation comes from HoverCard, not a rail-side reach-in", () => {
    expect(RAIL_CSS).not.toMatch(/\.sessionTitle(?![A-Za-z])/);
  });
});

describe("unread title weight (RailRow.module.css)", () => {
  // jsdom evaluates no cascade, so these source assertions pin the weight
  // ladder itself: unread sits one rung above the row's baseline - semibold on
  // Compact, bold wherever the row's own baseline is already semibold.
  test("an unread title steps the regular baseline to semibold", () => {
    expect(topRuleBlock(RAIL_CSS, '.sessionTitleButton[data-unread="true"]')).toContain(
      "font-weight: var(--font-weight-semibold)",
    );
  });

  test("an unread title on a flat row steps the semibold baseline to bold", () => {
    expect(topRuleBlock(RAIL_CSS, '.flatSession .sessionTitleButton[data-unread="true"]')).toContain(
      "font-weight: var(--font-weight-bold)",
    );
  });

  test("an unread title on the phone/tablet rail steps the semibold baseline to bold", () => {
    // RailRow.module.css carries two max-width: 899px blocks and mediaBlock
    // returns the first; the weight ladder lives in the later one.
    const at = RAIL_CSS.lastIndexOf("@media (max-width: 899px)");
    expect(at).toBeGreaterThanOrEqual(0);
    const phoneBlock = blockBody(RAIL_CSS, RAIL_CSS.indexOf("{", at));
    expect(nestedRuleBlock(phoneBlock, '.railRow .sessionTitleButton[data-unread="true"]')).toContain(
      "font-weight: var(--font-weight-bold)",
    );
  });

  test("an unread title inside a selected row steps the selected semibold baseline to bold", () => {
    // Selection already prints semibold on the row, so the rule must demand
    // both the selected ARIA state and the unread attribute: a read selected
    // row keeps the selectable-row recipe's semibold, and an unread
    // unselected row keeps the base semibold rung.
    const selectedUnread = topRuleBlock(
      RAIL_CSS,
      ':is([aria-selected="true"], [aria-current]:not([aria-current="false"])) .sessionTitleButton[data-unread="true"]',
    );
    expect(selectedUnread).toContain("font-weight: var(--font-weight-bold)");
  });
});

describe("flat session actions (RailRow.module.css)", () => {
  // A Three-lines row keeps its menu visible at rest on every surface,
  // matching the phone drawer; hover never gates it. jsdom evaluates no
  // cascade, so the pin is on the source.
  test("a flat session row keeps its actions visible without hover", () => {
    const flatActions = topRuleBlock(RAIL_CSS, ".railRow.flatSession .actions");
    expect(flatActions).toContain("opacity: 1");
    expect(flatActions).toContain("visibility: visible");
  });
});

describe("touch tap floor (RailRow.module.css, any-pointer: coarse)", () => {
  // shellguard's tap-target pass measures these in a real phone context; these
  // source assertions pin the rules themselves (jsdom evaluates no cascade).
  const coarseBlock = mediaBlock(RAIL_CSS, "any-pointer: coarse");

  test("long-press-enabled session titles meet the 44px floor in both dimensions", () => {
    const rule = nestedRuleBlock(coarseBlock, ".label.sessionTitleButton");
    expect(rule).toContain("min-width: var(--tap-min)");
    expect(rule).toContain("min-height: var(--tap-min)");
  });
});

describe("session row", () => {
  test("renders the session's title and running indicator", () => {
    const session = apiNode({ title: "Fix flaky test", state: "active" });
    render(<RailRow node={sessionRailNode(session)} info={info()} actions={actions()} />);
    expect(screen.getByText("Fix flaky test")).toBeTruthy();
    expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
  });

  test("clicking the label activates the row via info.activate", async () => {
    const rowInfo = info();
    render(<RailRow node={sessionRailNode(apiNode())} info={rowInfo} actions={actions()} />);
    await userEvent.setup().click(screen.getByText("Fix flaky test"));
    expect(rowInfo.activate).toHaveBeenCalledTimes(1);
  });

  test("shows no chevron for a leaf session (info.hasChildren false)", () => {
    render(<RailRow node={sessionRailNode(apiNode())} info={info({ hasChildren: false })} actions={actions()} />);
    expect(screen.queryByTestId("rail-chevron")).toBeNull();
  });

  // The chevron trails the title text, so a leaf row renders nothing for it
  // and reserves nothing either: unlike the old leading gutter (whose
  // conditional fill moved every title after it), a missing TRAILING chevron
  // leaves no hole - the label is the title line's first text either way.
  test("a leaf session renders no chevron and holds no slot for one", () => {
    render(<RailRow node={sessionRailNode(apiNode())} info={info({ hasChildren: false })} actions={actions()} />);
    expect(screen.queryByTestId("rail-chevron")).toBeNull();
    const label = screen.getByText("Fix flaky test");
    expect(label.nextElementSibling).toBeNull();
  });

  // Session rows are leaves in the flat rail - nothing nests under them
  // anymore - so the chevron contract lives on the rows that still branch:
  // projects and host groups.
  test("shows a chevron for a branch row that calls info.toggle", async () => {
    const rowInfo = info({ hasChildren: true, expanded: false });
    render(<RailRow node={projectRailNode(apiProject())} info={rowInfo} actions={actions()} />);
    // The chevron is deliberately aria-hidden (decorative mouse shortcut -
    // see widgets/tree's own doc comment and RailRow.tsx's Chevron), so
    // it's found by test id rather than an accessible role query.
    await userEvent.setup().click(screen.getByTestId("rail-chevron"));
    expect(rowInfo.toggle).toHaveBeenCalledTimes(1);
  });

  // The title line's anatomy is signal-dot (outdented) then label then
  // trailing chevron, in that order, on every row that branches at all -
  // a session row never does, so its title line is dot then label. This is
  // what keeps one title
  // x-position across a mixed tree: the dot hangs in the row's leading
  // padding (see .signal in RailRow.module.css), so it participates in the DOM
  // order without shifting the label.
  test("the title line is signal-dot then label on a (leaf) session row", () => {
    render(<RailRow node={sessionRailNode(apiNode({ state: "active" }))} info={info()} actions={actions()} />);
    const signal = screen.getByTestId("rail-row-signal");
    const label = screen.getByText("Fix flaky test");
    const titleLine = signal.parentElement;
    expect(titleLine).toBeTruthy();
    expect(titleLine?.firstElementChild).toBe(signal);
    expect(signal.nextElementSibling?.contains(label)).toBe(true);
  });

  test("a quiet row holds no signal slot; its title line leads with the label", () => {
    render(<RailRow node={sessionRailNode(apiNode({ state: "idle" }))} info={info()} actions={actions()} />);
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    const label = screen.getByText("Fix flaky test");
    expect(label.closest(`.${railStyles.titleLine}`)?.firstElementChild?.contains(label)).toBe(true);
  });

  test("shows no Badge for a leaf session that itself needs you (the Cadence dot already covers it)", () => {
    render(<RailRow node={sessionRailNode(apiNode({ state: "awaiting" }))} info={info()} actions={actions()} />);
    expect(screen.queryByText("1")).toBeNull();
    expect(screen.queryByText("0")).toBeNull();
  });

  // --- a session that has never run says so ------------------------------
  //
  // An empty-prompt spawn starts a session dormant (kata ytpa), and the server
  // reports it "idle" - the same word a session that ran and went quiet gets.
  // Every quiet row is title + age, so the two were the same row. Worse, the
  // age READ as activity: it falls back to the creation time, so a session that
  // has never done anything showed a confident "now" or "4m".
  //
  // The row spends no new space on this. The one slot that was actively lying -
  // the age - is the slot that carries the correction, so a dormant row stays
  // one line and the mobile drawer still shows the same six rows.

  test("a dormant row says it has not started, in place of an age that would read as activity", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "idle", updated_at: minutesAgo(4), dormant: true }))}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.getByTestId("rail-row-not-started").textContent).toBe("Not started");
    expect(screen.queryByTestId("rail-row-time")).toBeNull();
  });

  test("a session that has run keeps its age", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "idle", updated_at: minutesAgo(4), dormant: false }))}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.getByTestId("rail-row-time").textContent).toBe("4m");
    expect(screen.queryByTestId("rail-row-not-started")).toBeNull();
  });

  // The moment a dormant session is given something to do it is working, and
  // the row must say THAT. Dormancy is only ever the most useful thing to
  // report on a row that is otherwise quiet.
  test.each(["active", "warning", "errored"] as const)(
    "a signal state (%s) outranks dormancy in the right slot",
    (state) => {
      render(
        <RailRow
          node={sessionRailNode(apiNode({ state, updated_at: minutesAgo(0), dormant: true }))}
          info={info()}
          actions={actions()}
        />,
      );
      expect(screen.queryByTestId("rail-row-not-started")).toBeNull();
      expect(screen.getByTestId("rail-row-time").textContent).toBe("now");
    },
  );

  test("a pending question outranks dormancy in the right slot", () => {
    render(
      <RailRow
        node={sessionRailNode(
          apiNode({ state: "awaiting", ask_pending: true, updated_at: minutesAgo(0), dormant: true }),
        )}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.queryByTestId("rail-row-not-started")).toBeNull();
    expect(screen.getByTestId("rail-row-time").textContent).toBe("now");
  });

  test("shows no timestamp when the session carries no age", () => {
    render(<RailRow node={sessionRailNode(apiNode({ state: "active" }))} info={info()} actions={actions()} />);
    expect(screen.queryByTestId("rail-row-time")).toBeNull();
  });

  // The stamp is a CLOCK, not a snapshot. An idle session produces no further
  // navigation data, so a label derived only when its summary arrives freezes
  // at the value it read then ("now") until a full page refresh. The row has to
  // derive it from the summary's updated_at anchor against the rail clock.
  test("an idle row's age advances with the rail clock, with no new data", () => {
    vi.useFakeTimers();
    try {
      const start = Date.parse("2026-01-01T00:00:00Z");
      vi.setSystemTime(start);
      // One second old at mount: the label reads "now"...
      const session = apiNode({
        state: "idle",
        updated_at: new Date(start - 1_000).toISOString(),
      });
      render(
        <RailTickProvider>
          <RailRow node={sessionRailNode(session)} info={info()} actions={actions()} />
        </RailTickProvider>,
      );
      expect(screen.getByTestId("rail-row-time").textContent).toBe("now");
      // ...and a minute later it must have clicked forward on its own.
      act(() => {
        vi.advanceTimersByTime(60_000);
      });
      expect(screen.getByTestId("rail-row-time").textContent).toBe("1m");
    } finally {
      vi.useRealTimers();
    }
  });

  test("menu offers 'Pin this session…' for an unassigned top-level session, assigning through onPinSession", async () => {
    const acts = actions();
    const session = renderRow({ pin_section_id: undefined, ref: "local:a" }, acts);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Pin this session…" }));
    // The shared SessionMenu owns the picker now (one owner per dialog) -
    // the row's duty stops at feeding the picked target out through
    // onPinSession.
    await user.click(await screen.findByRole("button", { name: "Client" }));
    await waitFor(() =>
      expect(acts.onPinSession).toHaveBeenCalledWith(
        session,
        { section_id: "sec_1" },
        { id: "sec_1", name: "Client", member_count: 0 },
      ),
    );
  });

  test("menu offers 'Unpin' for an assigned top-level session", async () => {
    const acts = actions();
    const session = apiNode({ pin_section_id: "research" });
    render(<RailRow node={sessionRailNode(session)} info={info()} actions={acts} />);
    const user = await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: "Pin this session…" })).toBeNull();
    await user.click(screen.getByRole("menuitem", { name: "Unpin" }));
    expect(acts.onUnpinRequest).toHaveBeenCalledWith(session);
  });

  // The unified menu keeps one stable item list, so Rename is always LISTED -
  // a session whose wire `rename` flag is absent gets it disabled instead of
  // dropped.
  test("menu disables Rename when the session does not support it", async () => {
    renderRow({ rename: false });
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Rename" }).getAttribute("aria-disabled")).toBe("true");
  });

  test("menu offers Rename when the session supports it, saving through onRenameSession", async () => {
    const acts = actions();
    const session = renderRow({ rename: true }, acts);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Rename" }));
    const dialog = screen.getByRole("dialog", { name: "Rename session" });
    const input = within(dialog).getByLabelText("Name");
    await user.clear(input);
    await user.type(input, "New name");
    await user.click(within(dialog).getByRole("button", { name: "Rename" }));
    await waitFor(() => expect(acts.onRenameSession).toHaveBeenCalledWith(session, "New name"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  test("opening Rename keeps the row hover card dismissed while the modal holds focus, and restores cleanly after close", async () => {
    const acts = actions();
    const session = apiNode({ rename: true });
    render(
      <>
        <div role="treeitem" tabIndex={0}>
          <RailRow node={sessionRailNode(session)} info={info()} actions={acts} />
        </div>
        <button type="button">Outside</button>
      </>,
    );
    const row = screen.getByRole("treeitem");
    const outside = screen.getByRole("button", { name: "Outside" });

    act(() => row.focus());
    expect(screen.getByRole("tooltip")).toBeTruthy();

    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Rename" }));

    const dialog = screen.getByRole("dialog");
    expect(row.contains(dialog)).toBe(false);
    expect(document.body.contains(dialog)).toBe(true);
    expect(dialog.contains(document.activeElement)).toBe(true);
    expect(screen.queryByRole("tooltip")).toBeNull();
    expect(row.getAttribute("aria-describedby")).toBeNull();

    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    act(() => outside.focus());
    expect(screen.queryByRole("tooltip")).toBeNull();

    const hoveredCard = hoverForTooltip(screen.getByTestId("rail-row-title"));
    expect(hoveredCard).toBeTruthy();
    fireEvent.mouseLeave(screen.getByTestId("rail-row-title"));
    expect(screen.queryByRole("tooltip")).toBeNull();

    act(() => row.focus());
    const focusedCard = screen.getByRole("tooltip");
    expect(row.getAttribute("aria-describedby")).toBe(focusedCard.id);
  });

  test("menu offers 'Archive' for a session outside the archived tier, and calls onToggleArchiveSession", async () => {
    const acts = actions();
    const session = apiNode({ tier: "current" });
    render(<RailRow node={sessionRailNode(session)} info={info()} actions={acts} />);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Archive" }));
    expect(acts.onToggleArchiveSession).toHaveBeenCalledWith(session);
  });

  test("menu offers 'Unarchive' for a session already in the archived tier", async () => {
    render(<RailRow node={sessionRailNode(apiNode({ tier: "archived" }))} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Unarchive" })).toBeTruthy();
  });

  // Archive is a decision about a TOP-LEVEL row, and only a top-level row can
  // act on it: the server stores one archive decision per session id, and a
  // nested row has no independent existence in the tree its parent isn't
  // already deciding for. hubcore's nodeKind (internal/hubcore/tree.go) names
  // the two kinds that are never top-level - "subagent" (nested under its
  // parent) and "fork" (a snapshotted original nested under the branch that
  // superseded it) - so `kind` is the whole test, at any depth.
  for (const kind of ["subagent", "fork"]) {
    test(`menu omits Archive on a ${kind} row - only top-level sessions are archivable`, async () => {
      render(<RailRow node={sessionRailNode(apiNode({ kind, tier: "current" }))} info={info()} actions={actions()} />);
      // The unified menu is on every session row (the pane items are always
      // meaningful), so the trigger is always there - what the row loses is
      // the organization group.
      await openMenu(/actions for/i);
      expect(screen.queryByRole("menuitem", { name: "Archive" })).toBeNull();
      expect(screen.queryByRole("menuitem", { name: "Unarchive" })).toBeNull();
    });
  }

  // Delete (kata n15j) is a decision about a TOP-LEVEL LOCAL session: it
  // targets a stable local session ref (identifier.ValidateSessionID via
  // cmd/evener-hub/app_session_delete.go), so it is offered unconditionally
  // for a top-level local row - including a live one, which the server
  // refuses via the same skipped/toast path deleteProject already uses for a
  // session that raced back to live (no client-side liveness gate to
  // duplicate the server's own crash-vs-live predicate).
  test("menu offers 'Delete…' for a top-level local session, confirming through onDeleteSession", async () => {
    const acts = actions();
    const session = renderRow({ host_id: "local", state: "ended", live: false }, acts);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Delete…" }));
    const dialog = screen.getByRole("dialog", { name: "Delete session?" });
    await user.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(acts.onDeleteSession).toHaveBeenCalledWith(session));
  });

  // "do not offer this capability for remote-source threads" (kata n15j) -
  // the menu itself withholds Delete for a non-local session rather than
  // relying solely on the server's own isLocalRouteID refusal.
  test("menu omits Delete for a remote-source session", async () => {
    render(<RailRow node={sessionRailNode(apiNode({ host_id: "remote" }))} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: "Delete…" })).toBeNull();
  });

  // Delete is scoped like Archive: only a top-level row names a real,
  // independently deletable session (see the Archive loop's own comment
  // above for why these two kinds are never top-level).
  for (const kind of ["subagent", "fork"]) {
    test(`menu omits Delete on a ${kind} row - only top-level sessions are deletable`, async () => {
      render(<RailRow node={sessionRailNode(apiNode({ kind, host_id: "local" }))} info={info()} actions={actions()} />);
      await openMenu(/actions for/i);
      expect(screen.queryByRole("menuitem", { name: "Delete…" })).toBeNull();
    });
  }

  // Favorite is scoped for the same reason as Archive: session rows use the
  // separate session-pin action.
  for (const kind of ["subagent", "fork"]) {
    test(`menu omits pin and unpin on a ${kind} row`, async () => {
      render(<RailRow node={sessionRailNode(apiNode({ kind }))} info={info()} actions={actions()} />);
      await openMenu(/actions for/i);
      expect(screen.queryByRole("menuitem", { name: "Pin this session…" })).toBeNull();
      expect(screen.queryByRole("menuitem", { name: "Unpin" })).toBeNull();
    });
  }

  // With pin, archive and delete gone, a subagent's unified menu is down to
  // the items that are always meaningful: the pane group, Rename (disabled -
  // the wire withholds `rename` from every nested/synthetic node), and
  // Shut down.
  test("a subagent row's menu is panes + rename + shut down only", async () => {
    renderRow({ kind: "subagent", rename: false });
    await openMenu(/actions for/i);
    const items = screen.getAllByRole("menuitem").map((el) => el.textContent);
    expect(items).toEqual(["Overview", "Rename", "Shut down"]);
  });

  // The row's menu is THE shared SessionMenu now - the same item list, in the
  // same order, the session pane's chrome shows (SessionMenu.test.tsx pins
  // the component's own copy of this contract).
  test("session row menu is the unified menu: panes group first, shut down present", async () => {
    renderRow({ kind: "session", host_id: "local", state: "ended", live: false });
    await openMenu(/actions for/i);
    const items = screen.getAllByRole("menuitem").map((el) => el.textContent);
    expect(items).toEqual([
      "Overview",
      "Rename",
      "Pin this session…",
      "Archive",
      "Shut down",
      "Force shutdown…",
      "Delete…",
    ]);
  });

  test("Overview dispatches the row's session", async () => {
    const acts = actions();
    const session = renderRow({}, acts);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Overview" }));
    expect(acts.onOpenOverview).toHaveBeenCalledWith(session);
  });

  test("a retained Details pane does not mark closed Overview on mobile", async () => {
    const restoreViewport = installMobileViewport();
    try {
      workspaceStore.getState().openPane("sessionDetails", { ref: "local:a" });
      renderRow();
      await openMenu(/actions for/i);
      expect(screen.getByRole("menuitem", { name: "Overview" })).toBeTruthy();
    } finally {
      restoreViewport();
    }
  });

  test("a retained Details pane does not mark closed Overview on desktop", async () => {
    workspaceStore.getState().openPane("sessionDetails", { ref: "local:a" });
    renderRow();
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Overview" })).toBeTruthy();
  });

  test("a pure focus move refreshes the Activity check (the ✓ names the session the sidebar shows)", async () => {
    // The sidebar's scope follows workspace focus. Subscribing to the sidebar
    // store alone leaves the ✓ on the session the sidebar showed BEFORE the
    // focus move - and clicking it re-scopes where a close was implied.
    workspaceStore.getState().openPane("session", { ref: "local:a" });
    activitySidebarStore.getState().openWith();
    renderRow();
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Overview ✓" })).toBeTruthy();
    act(() => {
      workspaceStore.getState().openPane("session", { ref: "local:other" });
    });
    // The row re-rendered on the focus change: the item is plain again.
    expect(await screen.findByRole("menuitem", { name: "Overview" })).toBeTruthy();
  });

  test("the Tasks menu item is absent while the sidebar shows its tab", async () => {
    workspaceStore.getState().openPane("session", { ref: "local:a" });
    activitySidebarStore.getState().openWith("tasks");
    renderRow();
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
  });

  test("the Tasks menu item is absent while the sidebar shows another tab", async () => {
    workspaceStore.getState().openPane("session", { ref: "local:a" });
    activitySidebarStore.getState().openWith("agents");
    renderRow();
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
  });

  test("the Tasks menu item is absent when a sessionTasks pane is open", async () => {
    workspaceStore.getState().openPane("sessionTasks", { ref: "local:a" });
    renderRow();
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
  });

  test("the Tasks menu item is absent on mobile", async () => {
    const restoreViewport = installMobileViewport();
    try {
      workspaceStore.getState().openPane("sessionTasks", { ref: "local:a" });
      renderRow();
      await openMenu(/actions for/i);
      expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
    } finally {
      restoreViewport();
    }
  });

  test("shut down confirms through onShutdownSession", async () => {
    const acts = actions();
    const session = renderRow({}, acts);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Shut down" }));
    const dialog = screen.getByRole("dialog", { name: "Shut down this session?" });
    await user.click(within(dialog).getByRole("button", { name: "Shut down" }));
    await waitFor(() => expect(acts.onShutdownSession).toHaveBeenCalledWith(session));
  });

  // A live-tier row's own Tier/PinSectionID/Rename fields must all survive the
  // duplicate projection. RailRow reads pin_section_id/rename directly,
  // regardless of the session's real decisions, since the navigation
  // projection stamps the live tier separately. RailRow never gated
  // these on tier itself - it just reads session.favorite/session.rename
  // directly, same as every other row - so once the hub fix landed, this
  // was already correct with no rail-side code change; pinned explicitly
  // here (rather than left to incidental coverage from fixtures that never
  // set tier at all) since a live row is the realistic shape a reviewer
  // would specifically want proof for. The star stays hidden: a
  // cross-project tier root (Live, like a named pin section) never carries
  // the pin star at all.
  test("Unpin and Rename work on a live-tier duplicate, and its pin star stays hidden", async () => {
    const acts = actions();
    const session = apiNode({ tier: "live", pin_section_id: "research", rename: true });
    render(<RailRow node={sessionRailNode(session, { crossProjectTier: true })} info={info()} actions={acts} />);

    expect(screen.queryByTestId("favorite-star")).toBeNull();
    const user = await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Unpin" })).toBeTruthy();
    await user.click(screen.getByRole("menuitem", { name: "Rename" }));
    // The dialog opens prefilled with the current title; saving unchanged
    // still round-trips through onRenameSession.
    const dialog = screen.getByRole("dialog", { name: "Rename session" });
    await user.click(within(dialog).getByRole("button", { name: "Rename" }));
    await waitFor(() => expect(acts.onRenameSession).toHaveBeenCalledWith(session, session.title));
  });
});

describe("project row", () => {
  test("descendant-only project changes do not invoke the project RailRow again", () => {
    // This fails until RailRow's memo boundary compares project rows by the
    // fields ProjectRow renders/captures instead of by ancestor node identity.
    const observer = vi.fn();
    const rowInfo = info({ hasChildren: true });
    const rowActions = actions();
    const firstSession = apiNode({ row_id: "project:p1:local:first", ref: "local:first", session_id: "first" });
    const secondSession = apiNode({ row_id: "project:p1:local:second", ref: "local:second", session_id: "second" });
    const firstProject = apiProject({ sessions: [firstSession] });
    const { rerender } = render(
      <RailRenderObserver value={observer}>
        <RailRow
          node={projectRailNode(firstProject, [sessionRailNode(firstSession)])}
          info={rowInfo}
          actions={rowActions}
        />
      </RailRenderObserver>,
    );
    expect(observer).toHaveBeenCalledTimes(1);
    observer.mockClear();

    rerender(
      <RailRenderObserver value={observer}>
        <RailRow
          node={projectRailNode({ ...firstProject, sessions: [secondSession] }, [sessionRailNode(secondSession)])}
          info={rowInfo}
          actions={rowActions}
        />
      </RailRenderObserver>,
    );

    expect(observer).toHaveBeenCalledTimes(0);
  });

  test.each([
    ["node id", (node: ProjectRailNode) => ({ ...node, id: "projectnode:p1-replaced" })],
    ["display name", (node: ProjectRailNode) => ({ ...node, displayName: "Decorated project" })],
    ["resource error", (node: ProjectRailNode) => ({ ...node, resourceError: "load failed" })],
    ["retry callback", (node: ProjectRailNode) => ({ ...node, retry: vi.fn() })],
    ["project key", (node: ProjectRailNode) => ({ ...node, project: { ...node.project, key: "p2" } })],
    ["project name", (node: ProjectRailNode) => ({ ...node, project: { ...node.project, name: "Renamed" } })],
    [
      "project working directory",
      (node: ProjectRailNode) => ({ ...node, project: { ...node.project, working_dir: "/repo/next" } }),
    ],
    [
      "project rollup state",
      (node: ProjectRailNode) => ({ ...node, project: { ...node.project, rollup_state: "active" } }),
    ],
    ["project attention count", (node: ProjectRailNode) => ({ ...node, project: { ...node.project, rollup_attn: 2 } })],
    ["project favorite", (node: ProjectRailNode) => ({ ...node, project: { ...node.project, favorite: true } })],
    [
      "project archive state",
      (node: ProjectRailNode) => ({ ...node, project: { ...node.project, is_archived: true } }),
    ],
  ] as const)("%s changes still invoke the project RailRow", (_name, change) => {
    const observer = vi.fn();
    const rowInfo = info();
    const rowActions = actions();
    const firstNode = { ...projectRailNode(apiProject()), retry: vi.fn() };
    const { rerender } = render(
      <RailRenderObserver value={observer}>
        <RailRow node={firstNode} info={rowInfo} actions={rowActions} />
      </RailRenderObserver>,
    );
    observer.mockClear();

    rerender(
      <RailRenderObserver value={observer}>
        <RailRow node={change(firstNode)} info={rowInfo} actions={rowActions} />
      </RailRenderObserver>,
    );

    expect(observer).toHaveBeenCalledTimes(1);
  });

  test.each([undefined, "devbox"])("project menu opens contextual settings on host %s", async (host) => {
    window.history.replaceState({}, "", "/settings/theme?host=previous-host");
    render(
      <RailRow
        node={
          { ...projectRailNode(apiProject({ working_dir: "/repo/with spaces" })), spawnHost: host } as ProjectRailNode
        }
        info={info({ hasChildren: true })}
        actions={actions()}
      />,
    );
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Project settings" }));
    expect(window.location.pathname).toBe("/settings/project");
    const params = new URLSearchParams(window.location.search);
    expect(params.get("cwd")).toBe("/repo/with spaces");
    expect(params.get("host")).toBe(host ?? null);
    window.history.replaceState({}, "", "/");
  });

  test("changed retry, spawn directory, and project action input replace captured project-row behavior", async () => {
    window.history.replaceState({}, "", "/");
    const observer = vi.fn();
    const rowInfo = info();
    const firstRetry = vi.fn();
    const secondRetry = vi.fn();
    const rowActions = actions();
    const firstProject = apiProject({ working_dir: "/repo/first" });
    const secondProject = { ...firstProject, key: "p2", working_dir: "/repo/next" };
    const { rerender } = render(
      <RailRenderObserver value={observer}>
        <RailRow
          node={{ ...projectRailNode(firstProject), resourceError: "load failed", retry: firstRetry }}
          info={rowInfo}
          actions={rowActions}
        />
      </RailRenderObserver>,
    );
    observer.mockClear();

    rerender(
      <RailRenderObserver value={observer}>
        <RailRow
          node={{
            ...projectRailNode(secondProject),
            id: "projectnode:p1",
            resourceError: "load failed",
            retry: secondRetry,
          }}
          info={rowInfo}
          actions={rowActions}
        />
      </RailRenderObserver>,
    );

    expect(observer).toHaveBeenCalledTimes(1);
    await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
    expect(firstRetry).not.toHaveBeenCalled();
    expect(secondRetry).toHaveBeenCalledTimes(1);
    await userEvent.setup().click(screen.getByRole("button", { name: "New session in Proj" }));
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Fnext");
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    expect(rowActions.onToggleFavoriteProject).toHaveBeenCalledWith(secondProject);
    window.history.replaceState({}, "", "/");
  });

  // A host-first copy's + button must launch on the host the copy nests
  // under, or every host's copy silently spawns on this hub.
  test("a project copy's New-session button prefills the copy's host", async () => {
    seedSources([
      { id: "local", label: "this host", kind: "local", online: true },
      { id: "devbox", label: "devbox", kind: "appwire", online: true },
    ]);
    render(
      <RailRow
        node={
          {
            ...projectRailNode(apiProject({ working_dir: "/repo/next" })),
            id: "projectnode:p1@devbox",
            spawnHost: "devbox",
          } as ProjectRailNode
        }
        info={info({ hasChildren: true })}
        actions={actions()}
      />,
    );
    await userEvent.setup().click(screen.getByRole("button", { name: "New session in Proj" }));
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Fnext&host=devbox");
    window.history.replaceState({}, "", "/");
    // The copy's own menu makes the same host claim.
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "New session" }));
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Fnext&host=devbox");
    window.history.replaceState({}, "", "/");
  });

  // The Spawn picker refuses an offline host; the copy's own affordances
  // must not offer a launch that would silently fall back to this hub with
  // the remote working_dir.
  test("an offline host copy offers no New-session launch", async () => {
    seedSources([
      { id: "local", label: "this host", kind: "local", online: true },
      { id: "ci-runner", label: "ci-runner", kind: "appwire", online: false },
    ]);
    const offlineCopy = {
      ...projectRailNode(apiProject()),
      id: "projectnode:p1@ci-runner",
      spawnHost: "ci-runner",
    } as ProjectRailNode;
    render(<RailRow node={offlineCopy} info={info({ hasChildren: true })} actions={actions()} />);
    expect(screen.queryByRole("button", { name: "New session in Proj" })).toBeNull();
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: "New session" })).toBeNull();
  });

  // A host the manifest no longer names must not offer a launch either:
  // Spawn's settled list would refuse the prefilled host and silently start
  // the session on this hub, with the remote working_dir. The display
  // default (unknown reads online) is for chips, not launch decisions.
  test("a copy whose host the manifest no longer names offers no New-session launch", async () => {
    seedSources([{ id: "local", label: "this host", kind: "local", online: true }]);
    const removedCopy = {
      ...projectRailNode(apiProject()),
      id: "projectnode:p1@devbox",
      spawnHost: "devbox",
    } as ProjectRailNode;
    render(<RailRow node={removedCopy} info={info({ hasChildren: true })} actions={actions()} />);
    expect(screen.queryByRole("button", { name: "New session in Proj" })).toBeNull();
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: "New session" })).toBeNull();
  });

  // A local copy's + must claim its host too: the same project's copies
  // share one working_dir, so the draft's last-chosen host (say devbox)
  // must not survive a launch from this hub's copy.
  test("a local copy's New-session button names this hub, not the draft's last choice", async () => {
    seedSources([{ id: "local", label: "this host", kind: "local", online: true }]);
    const localCopy = {
      ...projectRailNode(apiProject({ working_dir: "/repo/next" })),
      id: "projectnode:p1@local",
      spawnHost: "local",
    } as ProjectRailNode;
    render(<RailRow node={localCopy} info={info({ hasChildren: true })} actions={actions()} />);
    await userEvent.setup().click(screen.getByRole("button", { name: "New session in Proj" }));
    expect(`${window.location.pathname}${window.location.search}`).toBe("/new?dir=%2Frepo%2Fnext&host=local");
    window.history.replaceState({}, "", "/");
  });

  test("a local copy's launch survives a manifest in flight (this hub is always launchable)", () => {
    seedSources([], { loading: true });
    const localCopy = {
      ...projectRailNode(apiProject()),
      id: "projectnode:p1@local",
      spawnHost: "local",
    } as ProjectRailNode;
    render(<RailRow node={localCopy} info={info({ hasChildren: true })} actions={actions()} />);
    expect(screen.getByRole("button", { name: "New session in Proj" })).toBeTruthy();
  });

  test("changed TreeRowInfo and actions identities still invoke the project RailRow and replace handlers", async () => {
    const observer = vi.fn();
    const firstInfo = info({ hasChildren: true });
    const secondInfo = info({ hasChildren: true });
    const firstActions = actions();
    const secondActions = actions();
    const node = projectRailNode(apiProject(), [sessionRailNode(apiNode())]);
    const { rerender } = render(
      <RailRenderObserver value={observer}>
        <RailRow node={node} info={firstInfo} actions={firstActions} />
      </RailRenderObserver>,
    );
    observer.mockClear();

    rerender(
      <RailRenderObserver value={observer}>
        <RailRow node={node} info={secondInfo} actions={firstActions} />
      </RailRenderObserver>,
    );
    expect(observer).toHaveBeenCalledTimes(1);
    await userEvent.setup().click(screen.getByText("Proj"));
    expect(firstInfo.activate).not.toHaveBeenCalled();
    expect(secondInfo.activate).toHaveBeenCalledTimes(1);
    observer.mockClear();

    rerender(
      <RailRenderObserver value={observer}>
        <RailRow node={node} info={secondInfo} actions={secondActions} />
      </RailRenderObserver>,
    );
    expect(observer).toHaveBeenCalledTimes(1);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    expect(firstActions.onToggleFavoriteProject).not.toHaveBeenCalled();
    expect(secondActions.onToggleFavoriteProject).toHaveBeenCalledWith(node.project);
  });

  test("non-project rows retain default memo behavior for a replaced node", () => {
    const observer = vi.fn();
    const rowInfo = info();
    const rowActions = actions();
    const session = apiNode();
    const firstNode = sessionRailNode(session);
    const { rerender } = render(
      <RailRenderObserver value={observer}>
        <RailRow node={firstNode} info={rowInfo} actions={rowActions} />
      </RailRenderObserver>,
    );
    observer.mockClear();

    rerender(
      <RailRenderObserver value={observer}>
        <RailRow
          node={{ ...firstNode, session: { ...session, title: "Replacement" } }}
          info={rowInfo}
          actions={rowActions}
        />
      </RailRenderObserver>,
    );

    expect(observer).toHaveBeenCalledTimes(1);
  });

  test("renders the project's name and compact rollup status", () => {
    const project = apiProject({ name: "prime-radiant", rollup_state: "errored" });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    expect(screen.getByText("prime-radiant")).toBeTruthy();
    expect(screen.getByRole("img", { name: "Failed" })).toBeTruthy();
  });

  // UX fix: two projects with the same name are disambiguated upstream in
  // railNodes.ts (projectDisplayLabels), which stamps the decorated label
  // onto ProjectRailNode.displayName - the row just has to prefer it.
  test("prefers node.displayName over the bare project name, when set", () => {
    const project = apiProject({ name: "frontend" });
    render(
      <RailRow
        node={{ ...projectRailNode(project), displayName: "frontend (repoA)" }}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.getByText("frontend (repoA)")).toBeTruthy();
    expect(screen.queryByText("frontend", { selector: "span" })).toBeNull();
  });

  test("falls back to the bare project name when displayName is unset (the common, non-colliding case)", () => {
    const project = apiProject({ name: "prime-radiant" });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    expect(screen.getByText("prime-radiant")).toBeTruthy();
  });

  test("shows an inline uncolored count beside the name when rollup_attn is nonzero, hides it when zero", () => {
    const { rerender } = render(
      <RailRow
        node={projectRailNode(apiProject({ rollup_attn: 3 }))}
        info={info({ hasChildren: true })}
        actions={actions()}
      />,
    );
    const count = screen.getByText("3");
    const titleLine = screen.getByText("Proj").closest(`.${railStyles.titleLine}`);
    expect(titleLine?.contains(count)).toBe(true);
    expect(count.closest(`.${railStyles.rightSlot}`)).toBeNull();
    expect(count.dataset.hue).toBeUndefined();
    const chevron = screen.getByTestId("rail-chevron");
    expect(Boolean(count.compareDocumentPosition(chevron) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);

    rerender(<RailRow node={projectRailNode(apiProject({ rollup_attn: 0 }))} info={info()} actions={actions()} />);
    expect(screen.queryByText("0")).toBeNull();
  });

  // A host-first copy claims no aggregate rollup: rollup_state and rollup_attn
  // are project-wide wire facts, and an honest per-host count would need wire
  // support the manifest does not carry - the same line the host group row
  // itself draws. The attention rows still surface in Needs-you.
  test("a host copy shows no project rollup signal or badge", () => {
    const copy = {
      ...projectRailNode(apiProject({ rollup_state: "warning", rollup_attn: 3 })),
      id: "projectnode:p1@devbox",
      spawnHost: "devbox",
    } as ProjectRailNode;
    render(<RailRow node={copy} info={info()} actions={actions()} />);
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    expect(screen.queryByText("3")).toBeNull();
  });

  // The canonical copy - the first in rail order, the same copy that
  // renders the project's overflow - is the one place the project-wide
  // rollup reads, so a collapsed host-first project still shows its
  // attention without claiming per-host counts under every host.
  test("the canonical copy carries the project's rollup, the one place it reads once", () => {
    const copy = {
      ...projectRailNode(apiProject({ rollup_state: "warning", rollup_attn: 3 })),
      id: "projectnode:p1@local",
      spawnHost: "local",
      canonicalCopy: true,
    } as ProjectRailNode;
    render(<RailRow node={copy} info={info()} actions={actions()} />);
    expect(screen.getByTestId("rail-row-signal")).toBeTruthy();
    expect(screen.getByText("3")).toBeTruthy();
  });

  // railNodes mints a fresh node when the canonical flip happens with the
  // copy's own id unchanged (a host-order change moved the first copy), so
  // the memo comparator must read the fields ProjectRow reads or the
  // memoized row keeps rendering the stale rollup.
  test("a canonical flip re-renders the memoized row, moving the rollup with it", () => {
    const project = apiProject({ rollup_state: "warning", rollup_attn: 3 });
    const before = {
      ...projectRailNode(project),
      id: "projectnode:p1@devbox",
      spawnHost: "devbox",
    } as ProjectRailNode;
    const after = {
      ...projectRailNode(project),
      id: "projectnode:p1@devbox",
      spawnHost: "devbox",
      canonicalCopy: true,
    } as ProjectRailNode;
    // Stable info/actions identities, the way Rail's Tree hands them down:
    // the node is the only thing that changed, so the memo decision rides
    // the node comparator alone.
    const rowInfo = info();
    const acts = actions();
    const { rerender } = render(<RailRow node={before} info={rowInfo} actions={acts} />);
    expect(screen.queryByText("3")).toBeNull();
    rerender(<RailRow node={after} info={rowInfo} actions={acts} />);
    expect(screen.getByText("3")).toBeTruthy();
  });

  // Project mutations are keyed by (source, project ID) - the row's menu
  // closes over the project object - so an ownership change (a host
  // attached or detached) must re-render the row or its actions fire with
  // the stale source list.
  test("an ownership change re-renders the memoized row, so actions carry the new sources", async () => {
    const before = {
      ...projectRailNode(apiProject({ sources: ["local", "devbox"] })),
      id: "projectnode:p1",
    } as ProjectRailNode;
    const afterProject = apiProject({ sources: ["local"] });
    const after = { ...projectRailNode(afterProject), id: "projectnode:p1" } as ProjectRailNode;
    const acts = actions();
    const rowInfo = info();
    const { rerender } = render(<RailRow node={before} info={rowInfo} actions={acts} />);
    rerender(<RailRow node={after} info={rowInfo} actions={acts} />);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    expect(acts.onToggleFavoriteProject).toHaveBeenCalledWith(afterProject);
  });

  test("menu offers 'Archive project' for an active project and calls onToggleArchiveProject", async () => {
    const acts = actions();
    const project = apiProject({ is_archived: false });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={acts} />);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Archive project" }));
    expect(acts.onToggleArchiveProject).toHaveBeenCalledWith(project);
  });

  test("menu offers 'Unarchive project' for an already-archived project", async () => {
    render(<RailRow node={projectRailNode(apiProject({ is_archived: true }))} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Unarchive project" })).toBeTruthy();
  });

  test("menu offers 'Delete project…' and calls onDeleteProjectRequest on select", async () => {
    const acts = actions();
    const project = apiProject({
      loaded: true,
      session_count: 1,
      sessions: [apiNode({ row_id: "project:p1:local:a" })],
    });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={acts} />);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Delete project…" }));
    expect(acts.onDeleteProjectRequest).toHaveBeenCalledWith(project);
  });

  // Deletion is local-only (cmd/evener-hub/project_delete.go refuses any
  // non-local or unknown source), but the row does not withhold the item on
  // that account: the judgement lives one level up, where the Rail's
  // onDeleteProjectRequest refuses a project a remote host also owns, with a
  // toast that names the hosts (Rail.test.tsx pins that). The person gets an
  // explanation instead of an item that is silently missing. These tests pin
  // the row's half of that split: the item is offered whatever the row's
  // ownership state reads as.
  test("menu offers 'Delete project…' for a project row a remote host also owns", async () => {
    const acts = actions();
    const project = apiProject({
      loaded: true,
      session_count: 2,
      sessions: [
        apiNode({ row_id: "project:p1:local:a" }),
        apiNode({ row_id: "project:p1:buildbox:t1", ref: "buildbox:t1", host_id: "buildbox", session_id: "t1" }),
      ],
    });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={acts} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
    // The rest of the project menu is untouched - and the row is still a
    // project row with its own actions.
    expect(screen.getByRole("menuitem", { name: "Archive project" })).toBeTruthy();
    expect(screen.getByRole("menuitem", { name: "New session" })).toBeTruthy();
    expect(acts.onDeleteProjectRequest).not.toHaveBeenCalled();
  });

  test("menu offers 'Delete project…' for a remote-only project row", async () => {
    const project = apiProject({
      loaded: true,
      session_count: 1,
      sessions: [
        apiNode({ row_id: "project:p1:buildbox:t1", ref: "buildbox:t1", host_id: "buildbox", session_id: "t1" }),
      ],
    });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
  });

  // A collapsed project loads its sessions on expand, so an unexpanded row
  // reads sessions: [] whatever a remote host owns - which is exactly why the
  // row's menu no longer reads ownership from them: the item is offered, and
  // the Rail's refusal is the guard.
  test("menu offers 'Delete project…' when the project's sessions have not loaded", async () => {
    const project = apiProject({ loaded: false, session_count: 2, sessions: [] });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
    // The rest of the project menu is unaffected.
    expect(screen.getByRole("menuitem", { name: "Archive project" })).toBeTruthy();
  });

  // The one unloaded row that is still knowably controller-only: a project with
  // no rows at all. session_count counts every source's top-level rows
  // (hubcore.TreeProject.TotalSessionCount), so zero means no host owns a
  // session here and the source-less request cannot address another project.
  test("menu keeps 'Delete project…' for an empty controller project", async () => {
    const project = apiProject({ loaded: false, session_count: 0, sessions: [] });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
  });

  // The navigation summary's own owning sources, which a controller-only
  // project omits: a present list settles ownership, and it lands on the Rail
  // side of the split, not the row's.
  test("menu offers 'Delete project…' when the summary names a remote owner", async () => {
    const project = withSources(apiProject(), ["local", "buildbox"]);
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
    expect(screen.getByRole("menuitem", { name: "New session" })).toBeTruthy();
  });

  test("menu keeps 'Delete project…' when the summary names only this controller as an owner", async () => {
    const project = withSources(apiProject(), ["local"]);
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
  });

  test("menu keeps 'Delete project…' for a project row only this controller owns", async () => {
    const project = apiProject({
      loaded: true,
      session_count: 1,
      sessions: [apiNode({ row_id: "project:p1:local:a" })],
    });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Delete project…" })).toBeTruthy();
  });

  test("a childless project renders no chevron; a parent project's chevron trails its name", () => {
    const { rerender } = render(
      <RailRow node={projectRailNode(apiProject())} info={info({ hasChildren: false })} actions={actions()} />,
    );
    expect(screen.queryByTestId("rail-chevron")).toBeNull();

    rerender(<RailRow node={projectRailNode(apiProject())} info={info({ hasChildren: true })} actions={actions()} />);
    // Inline, right after the project name - the same trailing position a
    // session row's chevron takes, before the star/Badge slots.
    const name = screen.getByText("Proj");
    expect(name.nextElementSibling).toBe(screen.getByTestId("rail-chevron"));
  });

  test("menu never offers Rename for a project row - only sessions can be renamed", async () => {
    render(<RailRow node={projectRailNode(apiProject())} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.queryByRole("menuitem", { name: "Rename" })).toBeNull();
  });

  test("shows a favorite star when the project is favorited, hides it otherwise", () => {
    const { rerender } = render(
      <RailRow node={projectRailNode(apiProject({ favorite: true }))} info={info()} actions={actions()} />,
    );
    expect(screen.getByTestId("favorite-star")).toBeTruthy();

    rerender(<RailRow node={projectRailNode(apiProject({ favorite: false }))} info={info()} actions={actions()} />);
    expect(screen.queryByTestId("favorite-star")).toBeNull();
  });

  test("menu offers 'Add to pinned' for an unfavorited project and calls onToggleFavoriteProject on select", async () => {
    const acts = actions();
    const project = apiProject({ favorite: false, key: "p1" });
    render(<RailRow node={projectRailNode(project)} info={info()} actions={acts} />);
    const user = await openMenu(/actions for/i);
    await user.click(screen.getByRole("menuitem", { name: "Add to pinned" }));
    expect(acts.onToggleFavoriteProject).toHaveBeenCalledWith(project);
  });

  test("menu offers 'Remove from pinned' for a favorited project", async () => {
    render(<RailRow node={projectRailNode(apiProject({ favorite: true }))} info={info()} actions={actions()} />);
    await openMenu(/actions for/i);
    expect(screen.getByRole("menuitem", { name: "Remove from pinned" })).toBeTruthy();
  });

  test("the synthetic '(no project)' bucket gets no actions menu at all - archive/delete always 400 for it server-side", () => {
    render(
      <RailRow
        node={projectRailNode(apiProject({ key: "no-project", name: "(no project)" }))}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.queryByRole("button")).toBeNull();
  });
});

// --- fix-wave: nested Menu triggers must not corrupt Tree's roving
// tabindex (Important) -----------------------------------------------
//
// These render RailRow through a REAL Tree (not the hand-built `info`
// double every other test in this file uses) - the bug this covers is
// specifically about Tree's own keyboard/focus machinery interacting with
// RailRow's content, which a fake `info` object can't exercise.
describe("roving-tabindex integration (Tree + RailRow)", () => {
  function twoSessionRows(): [SessionRailNode, SessionRailNode] {
    return [
      sessionRailNode(apiNode({ row_id: "rowA", ref: "local:a", title: "Row A" })),
      sessionRailNode(apiNode({ row_id: "rowB", ref: "local:b", title: "Row B" })),
    ];
  }

  function renderTree(nodes: SessionRailNode[], onActivate: (node: SessionRailNode) => void = () => {}) {
    return render(
      <Tree
        nodes={nodes}
        onToggle={() => {}}
        onActivate={onActivate}
        renderRow={(node, rowInfo) => <RailRow node={node} info={rowInfo} actions={actions()} />}
      />,
    );
  }

  test("only the roving treeitem is a Tab stop - neither row's actions trigger is", () => {
    renderTree(twoSessionRows());
    const treeitems = screen.getAllByRole("treeitem");
    expect(treeitems.map((el) => el.tabIndex)).toEqual([0, -1]); // Row A (first) starts as the roving one

    const triggers = screen.getAllByRole("button", { name: /actions for/i });
    expect(triggers).toHaveLength(2);
    for (const trigger of triggers) expect(trigger.tabIndex).toBe(-1);
  });

  test("focusing the roving treeitem exposes the session context without adding a title Tab stop", () => {
    vi.useFakeTimers();
    try {
      renderTree(twoSessionRows());
      const row = screen.getByRole("treeitem", { name: /Row A/ });
      const title = within(row).getByRole("button", { name: "Row A" });
      expect(title.tabIndex).toBe(-1);

      act(() => row.focus());
      act(() => vi.advanceTimersByTime(300));

      const card = screen.getByRole("tooltip");
      expect(within(card).getByRole("region", { name: "Summary" })).toBeTruthy();
      expect(row.getAttribute("aria-describedby")).toBe(card.id);
    } finally {
      vi.useRealTimers();
    }
  });

  test("clicking a session title activates its row without moving focus into the title control", async () => {
    const activate = vi.fn();
    const user = userEvent.setup();
    renderTree(twoSessionRows(), activate);
    const row = screen.getByRole("treeitem", { name: /Row A/ });
    act(() => row.focus());

    await user.click(within(row).getByRole("button", { name: "Row A" }));

    expect(activate).toHaveBeenCalledOnce();
    expect(document.activeElement).toBe(row);
  });

  test("clicking an unfocused session title moves the tree's roving focus to that row", async () => {
    const activate = vi.fn();
    const user = userEvent.setup();
    renderTree(twoSessionRows(), activate);
    const rowA = screen.getByRole("treeitem", { name: /Row A/ });
    const rowB = screen.getByRole("treeitem", { name: /Row B/ });
    act(() => rowA.focus());

    await user.click(within(rowB).getByRole("button", { name: "Row B" }));

    expect(activate).toHaveBeenCalledOnce();
    expect(document.activeElement).toBe(rowB);
    expect(rowA.tabIndex).toBe(-1);
    expect(rowB.tabIndex).toBe(0);
  });

  test("clicking a title moves focus from another control in the same row to the treeitem", async () => {
    const user = userEvent.setup();
    renderTree(twoSessionRows());
    const row = screen.getByRole("treeitem", { name: /Row A/ });
    const action = within(row).getByRole("button", { name: /actions for/i });
    act(() => action.focus());

    await user.click(within(row).getByRole("button", { name: "Row A" }));

    expect(document.activeElement).toBe(row);
  });

  test("a non-primary press on a title leaves focus and the event's default behavior alone", () => {
    renderTree(twoSessionRows());
    const rowA = screen.getByRole("treeitem", { name: /Row A/ });
    const rowB = screen.getByRole("treeitem", { name: /Row B/ });
    act(() => rowA.focus());

    const allowed = fireEvent.mouseDown(within(rowB).getByRole("button", { name: "Row B" }), { button: 1 });

    expect(allowed).toBe(true);
    expect(document.activeElement).toBe(rowA);
    expect(rowA.tabIndex).toBe(0);
    expect(rowB.tabIndex).toBe(-1);
  });

  test("clicking a session title releases unrelated editable focus", async () => {
    const activate = vi.fn();
    const user = userEvent.setup();
    const input = document.createElement("input");
    document.body.appendChild(input);
    try {
      renderTree(twoSessionRows(), activate);
      act(() => input.focus());

      await user.click(screen.getByRole("button", { name: "Row A" }));

      expect(activate).toHaveBeenCalledOnce();
      expect(document.activeElement).not.toBe(input);
      expect(document.activeElement).not.toBe(screen.getByRole("button", { name: "Row A" }));
    } finally {
      input.remove();
    }
  });

  test("Tab from before the tree lands on the roving treeitem, never a row's own trigger", async () => {
    render(
      <>
        <button type="button">Before</button>
        <Tree
          nodes={twoSessionRows()}
          onToggle={() => {}}
          onActivate={() => {}}
          renderRow={(node, rowInfo) => <RailRow node={node} info={rowInfo} actions={actions()} />}
        />
      </>,
    );
    const user = userEvent.setup();
    act(() => screen.getByRole("button", { name: "Before" }).focus());
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole("treeitem", { name: /Row A/ }));
  });

  test("ArrowDown on a row's trigger opens the menu; the tree's roving tabindex survives closing it again (post-Escape corruption probe)", () => {
    // Reproduces the reviewer's exact probe, inverted. The corruption is
    // NOT visible right after opening - FocusScope's own mount effect
    // (widgets/focusscope/index.tsx) captures document.activeElement as
    // its restore target, THEN focuses the popup's first item; that
    // second focus move bubbles back up to Row A's own treeitem (the
    // popup is rendered INSIDE it) and reasserts currentId="rowA" as a
    // side effect, momentarily masking the bug. But WITHOUT
    // stopPropagation, Tree's own moveTo("rowB") already ran (and moved
    // real DOM focus to Row B's treeitem) BEFORE that effect captured its
    // restore target - so the restore target FocusScope captured is Row
    // B's treeitem, not Row A's trigger. Closing the menu (Escape unmounts
    // FocusScope, running its cleanup) restores focus to that stale
    // target: Row B, silently stealing the roving tabindex out from under
    // Row A even though the menu that just closed belonged to Row A.
    renderTree(twoSessionRows());
    const rowATreeitem = screen.getByRole("treeitem", { name: /Row A/ });
    const rowBTreeitem = screen.getByRole("treeitem", { name: /Row B/ });
    const rowATrigger = within(rowATreeitem).getByRole("button", { name: /actions for/i });

    act(() => rowATrigger.focus());
    fireEvent.keyDown(rowATrigger, { key: "ArrowDown" });
    expect(screen.getByRole("menu")).toBeTruthy(); // the menu still opens

    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
    expect(screen.queryByRole("menu")).toBeNull(); // closed

    expect(rowATreeitem.tabIndex).toBe(0); // still Row A's roving tabindex...
    expect(rowBTreeitem.tabIndex).toBe(-1); // ...not silently moved to Row B
    expect(document.activeElement).toBe(rowATrigger); // and focus is back on Row A's own trigger
  });
});

// --- the actions share the right slot with the timestamp -----------------
//
// jsdom applies no stylesheet at all (vite.config.ts's test block enables
// no `css` processing), so "the revealed menu covers the timestamp" is not
// assertable against a rendered tree here. These read RailRow.module.css off
// disk and pin the structure that makes it true - same mechanism as
// styles/display-gates.test.ts and widgets/tooltip's own touch gate.
describe("shared right slot (RailRow.module.css)", () => {
  // 2026-08 sidebar UX rework, successor to the issue #196 fix it keeps the
  // guarantee of. The #196 rework made `.actions` a real in-flow flex item
  // beside the timestamp, so flexbox reserved it space and the trailing
  // disclosure chevron could never be laid out under it (the pre-#196
  // absolutely-positioned overlay swallowed the chevron's clicks, invisibly,
  // because CSS opacity never disables hit-testing). The cost was that every
  // row's title column stayed narrower by the menu's full width at rest as
  // much as on hover. The shared right slot keeps the structural guarantee -
  // the slot is the in-flow item, the chevron lives in .textCol to its LEFT -
  // while the menu and the timestamp share ONE grid cell: the menu borrows
  // the timestamp's space instead of adding its own, and the two swap
  // visibility on reveal. jsdom applies no stylesheet and
  // getBoundingClientRect() always reports zero there, so this describe block
  // can only pin the STYLESHEET CONTRACT (same discipline as
  // token-contract.test.ts); the actual non-overlap geometry and per-state
  // hit-testing, at real sidebar widths with a real truncating title, is
  // what layoutguard's rail-row-chevron-actions-overlap case proves against
  // a real browser.
  test("the actions share one grid cell with the right-slot occupant - never an overlay", () => {
    const slotRule = topRuleBlock(RAIL_CSS, ".rightSlot");
    expect(slotRule).toMatch(/display:\s*grid/);
    // The slot is the in-flow flex item (flexbox reserves its width, so the
    // chevron in .textCol can never be pushed underneath anything in it).
    expect(slotRule).toMatch(/flex:\s*none/);
    // Both children occupy the same area, so the slot is only ever as wide
    // as the WIDER of occupant and menu - the menu borrows the timestamp's
    // space rather than reserving its own beside it.
    const cellRule = topRuleBlock(RAIL_CSS, ".rightSlot > *");
    expect(cellRule).toMatch(/grid-area:\s*1\s*\/\s*1/);

    const actionsRule = topRuleBlock(RAIL_CSS, ".actions");
    expect(actionsRule).not.toMatch(/position:\s*absolute/);
    expect(actionsRule).not.toMatch(/\bright:\s*0/);
    // Hidden means BOTH: opacity never disables hit-testing (issue #196), so
    // visibility is what keeps the at-rest menu from eating the clicks it
    // covers.
    expect(actionsRule).toMatch(/opacity:\s*0/);
    expect(actionsRule).toMatch(/visibility:\s*hidden/);
  });

  test("a session row carries the treeitem's focus only while Tree reports it", () => {
    const { container, rerender } = render(
      <RailRow node={sessionRailNode(apiNode())} info={info({ focused: false })} actions={actions()} />,
    );
    const row = () => container.querySelector<HTMLElement>("[data-session-ref]");
    expect(row()?.dataset.rowFocused).toBeUndefined();
    rerender(<RailRow node={sessionRailNode(apiNode())} info={info({ focused: true })} actions={actions()} />);
    expect(row()?.dataset.rowFocused).toBe("true");
  });

  test("revealing the menu covers the occupant - and only on a hover-capable desktop pointer", () => {
    // The reveal flips BOTH halves of the shared cell. Menu side (top-level
    // rule): the same three conditions as ever - row hover, treeitem focus,
    // this row's own menu held open.
    const revealStart = RAIL_CSS.indexOf('.railRow[data-row-focused="true"] .actions');
    expect(revealStart, "row hover must reveal the actions").toBeGreaterThanOrEqual(0);
    const revealOpen = RAIL_CSS.indexOf("{", revealStart);
    expect(revealOpen, "the action reveal selectors must own a rule").toBeGreaterThan(revealStart);
    const revealBody = blockBody(RAIL_CSS, revealOpen);
    expect(revealBody).toMatch(/opacity:\s*1/);
    expect(revealBody).toMatch(/visibility:\s*visible/);
    const revealTargets = RAIL_CSS.slice(revealStart, revealOpen)
      .split(",")
      .map((s) => s.trim());
    expect(revealTargets).toEqual(
      expect.arrayContaining([
        '.railRow[data-row-focused="true"] .actions',
        '.actions:has([data-open="true"])',
        ".railRow:hover .actions",
      ]),
    );

    // Occupant side: the same three conditions hide the timestamp/Badge
    // under the menu. The flip lives inside a hover-capable desktop media
    // block - on touch the actions are always visible BESIDE the occupant
    // (the mobile block below), and a sticky tap-hover or treeitem focus
    // must never make the timestamp vanish out from under the row. Rules
    // nested in @media mangle the flat matchAll above, so this half is
    // pinned against the media block's own text.
    const flipMedia = mediaBlock(RAIL_CSS, "hover: hover) and (min-width: 900px");
    const flipBlock = nestedRuleBlock(flipMedia, '.railRow[data-row-focused="true"] .rightSlot > :not(.actions)');
    for (const selector of [
      '.railRow[data-row-focused="true"] .rightSlot > :not(.actions)',
      '.rightSlot:has([data-open="true"]) > :not(.actions)',
      ".railRow:hover .rightSlot > :not(.actions)",
    ]) {
      expect(flipMedia).toContain(selector);
    }
    expect(flipBlock).toMatch(/opacity:\s*0/);
    expect(flipBlock).toMatch(/visibility:\s*hidden/);
  });

  test("the disclosure chevron carries no stacking-order fix - it doesn't need one", () => {
    // The z-index approach the #196 rework replaced required
    // position:relative + z-index on .chevronButton to win a stacking fight
    // against .actions. Neither is needed (or wanted - see the describe
    // block's own comment) now that the chevron and the menu are
    // layout-disjoint by construction.
    const chevronRule = topRuleBlock(RAIL_CSS, ".chevronButton");
    expect(chevronRule).not.toMatch(/position:\s*relative/);
    expect(chevronRule).not.toMatch(/z-index:/);
  });

  test("nothing paints a mask over .actions - the shared cell needs no background to hide behind", () => {
    // The old absolute overlay needed a background (to match whatever it
    // covered) and a gradient + padding-left (so its leading edge didn't
    // slice covered text mid-glyph). An in-flow grid item covers its own
    // cell and nothing else, so none of that machinery belongs here - its
    // reappearance would be a sign the overlay design crept back in.
    const actionsRule = topRuleBlock(RAIL_CSS, ".actions");
    expect(actionsRule).not.toMatch(/background:/);
    expect(actionsRule).not.toMatch(/linear-gradient/);
    expect(actionsRule).not.toMatch(/padding-left:/);
  });

  // The signal dot keeps a FIXED width and refuses to flex: its outdent
  // arithmetic (margin-left cancels width + the title line's gap) only
  // holds if the box it cancels is a constant. jsdom applies no stylesheet,
  // so this is only checkable against the (comment-stripped) stylesheet
  // text.
  test("the .signal slot reserves a fixed width and never flexes", () => {
    const rule = topRuleBlock(RAIL_CSS, ".signal");
    expect(rule).toMatch(/width:\s*(var\(--space-\d+\)|\d+px)/);
    expect(rule).toMatch(/flex:\s*none|flex-shrink:\s*0/);
  });

  test("touch keeps the actions permanently open beside the occupant instead of relying on a hover it doesn't have", () => {
    // Below the mobile breakpoint there's no hover to reveal the actions
    // with, so this block forces them visible AND turns the shared cell back
    // into an ordinary flex row - on touch the occupant and the menu sit
    // side by side; the visibility swap above is a desktop-hover mechanism.
    // mediaBlock takes the condition without the query's outer parentheses.
    const mobileRules = mediaBlock(RAIL_CSS, MOBILE_QUERY.slice(1, -1));
    const rightSlotBlock = nestedRuleBlock(mobileRules, ".rightSlot");
    const actionsBlock = nestedRuleBlock(mobileRules, ".actions");
    expect(rightSlotBlock).toMatch(/display:\s*flex/);
    expect(actionsBlock).toMatch(/opacity:\s*1/);
    expect(actionsBlock).toMatch(/visibility:\s*visible/);
    expect(actionsBlock).not.toMatch(/position:/);
    expect(actionsBlock).not.toMatch(/background:/);
  });
});

describe("three-line session row CSS", () => {
  test("the host cue stays on one metadata line", () => {
    const hostRule = topRuleBlock(RAIL_CSS, ".flatMeta > [data-host-online]");
    expect(hostRule).toMatch(/white-space:\s*nowrap/);
  });

  test("the Manager badge stays on the three-line status line", () => {
    const statusLineRule = topRuleBlock(RAIL_CSS, ".flatStatus > .statusLine");
    expect(statusLineRule).toMatch(/display:\s*flex/);
    const managerRule = topRuleBlock(RAIL_CSS, '.statusLine > [data-kind="manager"]');
    expect(managerRule).toMatch(/flex:\s*none/);
  });

  test("the offline host suffix cannot be truncated away", () => {
    const hostRule = topRuleBlock(RAIL_CSS, ".flatMeta > [data-host-online]");
    expect(hostRule).toMatch(/display:\s*grid/);
    expect(hostRule).toMatch(/grid-template-columns:\s*minmax\(0,\s*auto\)\s*max-content/);
    expect(hostRule).toMatch(/min-width:\s*min-content/);
    expect(hostRule).not.toMatch(/overflow:\s*hidden/);

    const suffixStart = RAIL_CSS.indexOf(".hostCueSuffix");
    expect(suffixStart).toBeGreaterThanOrEqual(0);
    const suffixRule = blockBody(RAIL_CSS, RAIL_CSS.indexOf("{", suffixStart));
    expect(suffixRule).toMatch(/white-space:\s*nowrap/);

    const nameRule = topRuleBlock(RAIL_CSS, ".hostCueName");
    expect(nameRule).toMatch(/overflow:\s*hidden/);
    expect(nameRule).toMatch(/text-overflow:\s*ellipsis/);
  });
});

test("an incompatible daemon has an attention signal and restart instruction", () => {
  renderRow({ state: "restartRequired", live: true, branch: "" });
  expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
  const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
  expect(within(panel).getByText("Restart required")).toBeTruthy();
});

test("normalized navigation preserves own activity in the rendered sidebar", () => {
  const resource = normalizedRailResource(
    { kind: "project_page", projectKey: "project", tier: "current", offset: 0, limit: 50 },
    { state: "active", running_job_count: 0 },
    { state: "idle" },
  );
  const parent = [...selectRailModel(resource).sessions.values()].find((session) => session.ref === "parent");
  if (!parent) throw new Error("missing parent");
  render(<RailRow node={sessionRailNode(parent)} info={info()} actions={actions()} />);
  expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
});

test("normalized navigation preserves a resting parent's running job", () => {
  const resource = normalizedRailResource(
    { kind: "project_page", projectKey: "project", tier: "current", offset: 0, limit: 50 },
    { state: "idle", running_job_count: 1 },
    { state: "idle" },
  );
  const parent = [...selectRailModel(resource).sessions.values()].find((session) => session.ref === "parent");
  if (!parent) throw new Error("missing parent");
  render(<RailRow node={sessionRailNode(parent)} info={info()} actions={actions()} />);
  // The count survives the normalized graph, and the row reads it as a waiting
  // rest: no signal of its own, the hover card still carrying the job.
  expect(screen.queryByTestId("rail-row-signal")).toBeNull();
  const panel = hoverForTooltip(screen.getByText("Parent"));
  expect(within(panel).getByTestId("rail-context-jobs").textContent).toContain("1");
});

test("restart-required navigation disables daemon actions in the sidebar menu", async () => {
  renderRow({ state: "restartRequired", rename: false, live: true });
  await openMenu(/actions for/i);
  expect(screen.getByRole("menuitem", { name: "Shut down" }).getAttribute("aria-disabled")).toBe("true");
  expect(screen.getByRole("menuitem", { name: "Rename" }).getAttribute("aria-disabled")).toBe("true");
});

test("restart explanation survives job activity", () => {
  renderRow({
    state: "restartRequired",
    live: true,
    branch: "",
    running_job_count: 1,
  });
  expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
  const panel = hoverForTooltip(screen.getByText("Fix flaky test"));
  expect(within(panel).getByText("Restart required")).toBeTruthy();
  expect(within(panel).getByText("1 running")).toBeTruthy();
});

// The rail's organize-by host group row (a "Host, then project" top group, a
// "Project, then host" branch inside a project, or a Live-section
// subheader): a synthetic branch row with the project row's anatomy, a drawn
// host glyph where the signal dot would sit, and the session rows' own
// offline convention.
describe("host group row", () => {
  test("leads with the drawn host glyph and names the host by its id", () => {
    render(<RailRow node={hostGroupNode()} info={info({ hasChildren: true })} actions={actions()} />);
    const glyph = screen.getByTestId("rail-row-host-glyph");
    expect(glyph.tagName.toLowerCase()).toBe("svg");
    expect(glyph.getAttribute("aria-hidden")).toBe("true");
    expect(screen.getByText("devbox")).toBeTruthy();
  });

  test("names a host by its manifest label rather than its id, in the tooltip too", () => {
    const online = render(
      <RailRow
        node={hostGroupNode({ id: "host:local", host: { id: "local", label: "this host", online: true } })}
        info={info({ hasChildren: true })}
        actions={actions()}
      />,
    );
    expect(screen.getByText("this host")).toBeTruthy();
    expect(screen.getByTestId("rail-row-host-group").getAttribute("title")).toBe("Host this host");
    online.unmount();
    render(
      <RailRow
        node={hostGroupNode({ id: "host:local", host: { id: "local", label: "this host", online: false } })}
        info={info({ hasChildren: true })}
        actions={actions()}
      />,
    );
    expect(screen.getByTestId("rail-row-host-group").getAttribute("title")).toBe("Host this host is offline");
  });

  test("an online host reads plain and its tooltip names just the host", () => {
    render(<RailRow node={hostGroupNode()} info={info({ hasChildren: true })} actions={actions()} />);
    const label = screen.getByText("devbox");
    expect(label.className).not.toContain(railStyles.hostOffline as string);
    expect(screen.queryByTestId("rail-row-host-group-offline")).toBeNull();
    expect(screen.getByTestId("rail-row-host-group").getAttribute("title")).toBe("Host devbox");
  });

  test("an offline host reads italic-dimmed with an '(offline)' suffix and says so in its tooltip", () => {
    render(
      <RailRow
        node={hostGroupNode({ id: "host:ci-runner", host: { id: "ci-runner", label: "ci-runner", online: false } })}
        info={info({ hasChildren: true })}
        actions={actions()}
      />,
    );
    const label = screen.getByText("ci-runner");
    expect(label.className).toContain(railStyles.hostOffline as string);
    expect(screen.getByTestId("rail-row-host-group-offline").textContent).toBe(" (offline)");
    expect(screen.getByTestId("rail-row-host-group").getAttribute("title")).toBe("Host ci-runner is offline");
  });

  test("activates on label click, like its sibling rows", async () => {
    const rowInfo = info({ hasChildren: true });
    render(<RailRow node={hostGroupNode()} info={rowInfo} actions={actions()} />);
    await userEvent.setup().click(screen.getByText("devbox"));
    expect(rowInfo.activate).toHaveBeenCalledTimes(1);
  });

  test("carries a trailing chevron that toggles", async () => {
    const rowInfo = info({ hasChildren: true, expanded: false });
    render(<RailRow node={hostGroupNode()} info={rowInfo} actions={actions()} />);
    await userEvent.setup().click(screen.getByTestId("rail-chevron"));
    expect(rowInfo.toggle).toHaveBeenCalledTimes(1);
  });

  // A host is infrastructure, not triage: no state dot, no rollup badge (the
  // manifest carries no per-host attention count), and nothing to act on -
  // the rows under the group keep their own signals and menus.
  test("carries no signal dot, no badge, and nothing to click but itself", () => {
    render(<RailRow node={hostGroupNode()} info={info({ hasChildren: true })} actions={actions()} />);
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
    expect(screen.getByTestId("rail-row-host-group").textContent).toBe("devbox");
  });
});

// A section row built the way Rail builds one: the shared rule's verdict is
// stamped on the node, not read from a context at render time.
function sharedRuleSectionNode(session: RailSession): SessionRailNode {
  const classify = railUnreadClassifier([], () => false);
  const [node] = sessionNodes([session], (row) => classify(row).unseen === true);
  if (!node) throw new Error("sessionNodes returned no row");
  return node;
}

// Unread is a read signal, not a status: a session can need you with nothing
// new to read, or carry new replies that need nothing from you. The title's
// weight carries it; the row has no glyph of its own.
describe("unread title", () => {
  test("an unread session renders a semibold title instead of a dot in Compact and flat", () => {
    const node = sessionRailNode(apiNode({ updated_at: new Date(Date.now() - 60_000).toISOString() }), {
      unseen: true,
    });
    const { rerender } = render(<RailRow node={node} info={info()} actions={actions()} />);
    const compactTitle = screen.getByTestId("rail-row-title");
    expect(compactTitle.getAttribute("data-unread")).toBe("true");
    expect(within(compactTitle).getByTestId("rail-row-unread-label")).toBeTruthy();
    expect(screen.queryByTestId("rail-row-unread")).toBeNull();

    rerender(
      <RailFlatContext.Provider value={true}>
        <RailRow node={node} info={info()} actions={actions()} />
      </RailFlatContext.Provider>,
    );
    const flatTitle = screen.getByTestId("rail-row-title");
    expect(flatTitle.getAttribute("data-unread")).toBe("true");
    expect(within(flatTitle).getByTestId("rail-row-unread-label")).toBeTruthy();
    expect(screen.queryByTestId("rail-row-unread")).toBeNull();
    // A stacked row keeps the hidden label inside its one title span, so the
    // label adds no grid track (and no gap) to the title button's layout.
    const titleSpan = flatTitle.querySelector<HTMLElement>(`:scope > span.${railStyles.label}`);
    expect(titleSpan).not.toBeNull();
    expect(within(titleSpan as HTMLElement).getByTestId("rail-row-unread-label")).toBeTruthy();
    expect(flatTitle.querySelector(':scope > [data-testid="rail-row-unread-label"]')).toBeNull();
  });

  // The hidden label joins the title button's content, so its accessible name
  // needs an explicit space between the two parts; without one a screen
  // reader runs them together as a single word.
  test("names the unread label apart from the title in Compact and flat", () => {
    const node = sessionRailNode(apiNode({ updated_at: new Date(Date.now() - 60_000).toISOString() }), {
      unseen: true,
    });
    const { rerender } = render(<RailRow node={node} info={info()} actions={actions()} />);
    const compactTitle = screen.getByTestId("rail-row-title");
    const compactLabel = within(compactTitle).getByTestId("rail-row-unread-label");
    expect(accessibleName(compactTitle)).toContain(`${node.session.title} ${compactLabel.textContent?.trim()}`);

    rerender(
      <RailFlatContext.Provider value={true}>
        <RailRow node={node} info={info()} actions={actions()} />
      </RailFlatContext.Provider>,
    );
    const flatTitle = screen.getByTestId("rail-row-title");
    const flatLabel = within(flatTitle).getByTestId("rail-row-unread-label");
    expect(accessibleName(flatTitle)).toContain(`${node.session.title} ${flatLabel.textContent?.trim()}`);
  });

  test("a session with nothing new to read shows no unread title", () => {
    const node = sessionRailNode(apiNode());
    const { rerender } = render(<RailRow node={node} info={info()} actions={actions()} />);
    const compactTitle = screen.getByTestId("rail-row-title");
    expect(compactTitle.hasAttribute("data-unread")).toBe(false);
    expect(within(compactTitle).queryByTestId("rail-row-unread-label")).toBeNull();
    expect(screen.queryByTestId("rail-row-unread")).toBeNull();
    // A read row carries no label, so it carries no separator either: the
    // button's own text nodes are exactly the title, with no space left over
    // for text extraction to pick up.
    const ownText = Array.from(compactTitle.childNodes)
      .filter((child) => child.nodeType === Node.TEXT_NODE)
      .map((child) => child.textContent)
      .join("");
    expect(ownText).toBe(node.session.title);

    rerender(
      <RailFlatContext.Provider value={true}>
        <RailRow node={node} info={info()} actions={actions()} />
      </RailFlatContext.Provider>,
    );
    const flatTitle = screen.getByTestId("rail-row-title");
    expect(flatTitle.hasAttribute("data-unread")).toBe(false);
    expect(within(flatTitle).queryByTestId("rail-row-unread-label")).toBeNull();
    expect(screen.queryByTestId("rail-row-unread")).toBeNull();
    const flatTitleSpan = flatTitle.querySelector<HTMLElement>(`:scope > span.${railStyles.label}`);
    expect(flatTitleSpan?.textContent).toBe(node.session.title);
  });

  test("a row that needs you but has been read shows the needs-you dot and no unread title", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "awaiting", ask_pending: true }))}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.getByTestId("rail-row-title").hasAttribute("data-unread")).toBe(false);
    expect(within(screen.getByTestId("rail-row-signal")).getByRole("img", { name: "Needs you" })).toBeTruthy();
  });

  test("a finished row with new replies shows the unread title and no status dot", () => {
    render(
      <RailRow
        node={sessionRailNode(apiNode({ state: "idle" }), { unseen: true })}
        info={info()}
        actions={actions()}
      />,
    );
    expect(screen.getByTestId("rail-row-title").getAttribute("data-unread")).toBe("true");
    expect(screen.queryByTestId("rail-row-signal")).toBeNull();
  });

  test("a section row the shared rule reads as unread bolds too", () => {
    // No Live stamp on the node: only the shared rule's verdict can mark this
    // row, so the node the section builders hand over has to carry it.
    const node = sharedRuleSectionNode(
      apiNode({ state: "idle", turn_ended_at: new Date(Date.now() - 60_000).toISOString() }),
    );
    render(<RailRow node={node} info={info()} actions={actions()} />);
    expect(screen.getByTestId("rail-row-title").getAttribute("data-unread")).toBe("true");
  });

  test("the shared rule never bolds archived, dormant, or working-without-turn-end rows", () => {
    const classify = railUnreadClassifier([], () => false);
    const nodes = sessionNodes(
      [
        apiNode({ row_id: "project:p1:local:archived", ref: "local:archived", archived: true }),
        apiNode({ row_id: "project:p1:local:dormant", ref: "local:dormant", dormant: true }),
        apiNode({ row_id: "project:p1:local:active", ref: "local:active", state: "active" }),
      ],
      (row) => classify(row).unseen === true,
    );
    const { container } = render(
      nodes.map((node) => <RailRow key={node.id} node={node} info={info()} actions={actions()} />),
    );
    for (const node of nodes) {
      const row = container.querySelector(`[data-session-ref="${node.session.ref}"]`);
      expect(row).not.toBeNull();
      expect(
        within(row as HTMLElement)
          .getByTestId("rail-row-title")
          .hasAttribute("data-unread"),
      ).toBe(false);
    }
  });
});

describe("band row counts", () => {
  const bandNode = (band: BandRailNode["band"], count: number): BandRailNode => ({
    id: `band:${band}`,
    kind: "band",
    band,
    expanded: true,
    children: Array.from({ length: count }, (_, idx) => sessionRailNode(apiNode({ ref: `local:${band}-${idx}` }))),
  });

  test.each([
    { band: "needsYou" as const, count: 2 },
    { band: "working" as const, count: 6 },
    { band: "waiting" as const, count: 3 },
    { band: "idle" as const, count: 1 },
  ])("renders an uncolored inline count beside the label for $band", ({ band, count }) => {
    render(<RailRow node={bandNode(band, count)} info={info({ hasChildren: true })} actions={actions()} />);
    const numberEl = screen.getByTestId("rail-row-band-count");
    expect(numberEl.textContent).toBe(String(count));
    expect(numberEl.dataset.hue).toBeUndefined();
    const titleLine = screen.getByTestId("rail-row-band").querySelector(`.${railStyles.titleLine}`);
    expect(titleLine?.contains(numberEl)).toBe(true);
    const chevron = screen.getByTestId("rail-chevron");
    expect(Boolean(numberEl.compareDocumentPosition(chevron) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
  });

  test("a desktop Live row uses the three-line reading target: title, status, then age and project", () => {
    const rowInfo = info();
    const node = sessionRailNode(
      apiNode({
        state: "awaiting",
        ask_pending: true,
        project: "prime-radiant",
        updated_at: new Date(Date.now() - 60_000).toISOString(),
      }),
      { live: "question", liveHost: { label: "Build box", online: true } },
    );
    const { container } = render(<RailRow node={node} info={rowInfo} actions={actions()} />);
    const row = container.querySelector<HTMLElement>("[data-session-ref]");
    const title = screen.getByTestId("rail-row-title");
    const why = screen.getByTestId("rail-row-why");
    const age = screen.getByTestId("rail-row-time");
    // A Live row reads like the flat/mobile three-line row: the title button
    // holds all three lines, so there is no separate below-row.
    expect(row?.classList.contains(railStyles.flatSession as string)).toBe(true);
    expect(row?.classList.contains(railStyles.stackedRow as string)).toBe(false);
    expect(row?.querySelector(`.${railStyles.belowRow}`)).toBeNull();
    expect(title.contains(screen.getByTestId("rail-row-status"))).toBe(true);
    expect(title.contains(why)).toBe(true);
    expect(within(title).getByTestId("rail-row-time").textContent).toBe("1m");
    expect(within(title).getByText("prime-radiant")).toBeTruthy();
    expect(within(title).getByTestId("rail-row-why-host").textContent).toBe("Build box");
    expect(accessibleName(title)).toBe("Fix flaky test, Question, 1m · prime-radiant, Build box");
    // The age moved out of the right slot; the actions menu keeps it.
    expect(age.closest(`.${railStyles.rightSlot}`)).toBeNull();
    expect(row?.querySelector(`.${railStyles.rightSlot}`)?.contains(age)).toBe(false);
    fireEvent.click(row?.firstElementChild as HTMLElement);
    expect(rowInfo.activate).toHaveBeenCalledTimes(1);
  });

  test("an idle Live row shows its project in the three-line metadata", () => {
    const node = sessionRailNode(
      apiNode({ state: "idle", project: "evener", updated_at: new Date(Date.now() - 2 * 60_000).toISOString() }),
      { live: "idle" },
    );
    render(<RailRow node={node} info={info()} actions={actions()} />);
    const title = screen.getByTestId("rail-row-title");
    expect(within(title).getByText("evener")).toBeTruthy();
    expect(within(title).getByTestId("rail-row-time").textContent).toBe("2m");
  });

  test("an offline Live row keeps the offline suffix in its own element", () => {
    const node = sessionRailNode(apiNode({ state: "idle", project: "evener" }), {
      live: "idle",
      liveHost: { label: "Build box", online: false },
    });
    render(<RailRow node={node} info={info()} actions={actions()} />);
    const host = screen.getByTestId("rail-row-why-host");
    expect(host.textContent).toBe("Build box (offline)");
    expect(within(host).getByText("(offline)")).toBeTruthy();
  });

  test("a compact non-Live row keeps its quota wait below the title and its age in the right slot", () => {
    const rowInfo = info();
    const resumesAt = new Date(Date.now() + 90 * 60_000).toISOString();
    const node = sessionRailNode(
      apiNode({
        state: "active",
        updated_at: new Date(Date.now() - 60_000).toISOString(),
        failure: { title: "Usage limit reached", cause_kind: "provider", status: 429, resumes_at: resumesAt },
      }),
    );
    const { container } = render(<RailRow node={node} info={rowInfo} actions={actions()} />);
    const row = container.querySelector<HTMLElement>("[data-session-ref]");
    const title = screen.getByTestId("rail-row-title");
    const wait = screen.getByTestId("rail-row-quota-wait");
    const age = screen.getByTestId("rail-row-time");
    expect(row?.classList.contains(railStyles.stackedRow as string)).toBe(true);
    expect(row?.classList.contains(railStyles.flatSession as string)).toBe(false);
    expect(row?.firstElementChild?.contains(title)).toBe(true);
    expect(row?.firstElementChild?.contains(wait)).toBe(false);
    expect(age.closest(`.${railStyles.rightSlot}`)?.parentElement).toBe(row);
    expect(wait.closest(`.${railStyles.belowRow}`)?.parentElement).toBe(row);
    fireEvent.click(row?.firstElementChild as HTMLElement);
    expect(rowInfo.activate).toHaveBeenCalledTimes(1);
  });

  test("mobile row action visibility rules match portaled drawers outside [data-mobile]", () => {
    const css = readModuleCss(import.meta.url, "RailRow.module.css");
    expect(topRuleBlock(css, ":global(:root):has(:global([data-mobile])) .rightSlot")).toContain("display: flex");
    expect(topRuleBlock(css, ":global(:root):has(:global([data-mobile])) .actions")).toContain("visibility: visible");
    expect(css).not.toMatch(/(?<!:has\():global\(\[data-mobile\]\)\s+\.(rightSlot|actions)\b/);
  });
});

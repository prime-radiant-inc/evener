import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { APPWIRE_PROTOCOL_VERSION } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { useEffect } from "react";

import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { MotionProvider } from "../motion";
import { initNotifications, resetNotificationsForTests } from "../notifications";
import { cascadeClient, cascadeContext } from "../panes/zoom/cascadeTestUtils";
import type { SessionZoomParams } from "../panes/zoom/intent";
import { StubResizeObserver } from "../resizeObserverTestUtils";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import { resetAuthStatusesStoreForTests } from "../stores/authStatuses";
import { connectionStore } from "../stores/connection";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../stores/navigation/store";
import { resetPrefsStoreForTests } from "../stores/prefs";
import { activityDetailsThread, answerActivityRead } from "../stores/sessionActivityTestUtils";
import { resetSettingsHostForTests } from "../stores/settingsHost";
import { resetSettingsOverviewStoreForTests } from "../stores/settingsOverview";
import { resetThreadsStoreForTests } from "../stores/threads";
import { AppShell } from "./AppShell";
import { resetActivitySidebarStoreForTests } from "./activitybar/activitySidebarStore";
import { installLocationForRoute, navClient, navigationRead, warmRoute } from "./appShellTestUtils";
import { ClientProvider } from "./clientContext";
import { DockHost } from "./DockHost";
import { resetDockChunkForTests } from "./DockRegion";
import { paletteStore } from "./palette/paletteController";
import { getDockviewApi, resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

// Matches DockHost.tsx's own LAYOUT_STORAGE_KEY exactly (not exported - a
// deliberately internal implementation detail; duplicated here the same
// way DockHost.test.tsx's own LAYOUT_KEY is).
const LAYOUT_KEY = "evener.workspace.layout.v2";

const ALL_FEATURES_OFF = {
  threadList: false,
  threadTurnsList: false,
  turnStart: false,
  turnSteer: false,
  threadClear: false,
  threadShutdown: false,
  forkFromTurn: false,
  tasks: false,
  transcriptList: false,
  modelList: false,
  directoryComplete: false,
  auth: false,
};

const shellDir = dirname(fileURLToPath(import.meta.url));
const readStrippedCss = (relPath: string): string =>
  readFileSync(join(shellDir, relPath), "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
const appShellCss = readStrippedCss("AppShell.module.css");

test("keeps the desktop shell full-bleed contract in AppShell.module.css", () => {
  expect(appShellCss).not.toContain("padding: var(--space-4);");
  // No gap at any width: the rail sits flush against the workspace, its own
  // border-right hairline the only divider (2026-08 sidebar UX rework). A
  // reintroduced gap: on any .content rule is exactly the regression to catch.
  expect(appShellCss).not.toMatch(/\.content[^{]*\{[^}]*\bgap:/);
  expect(appShellCss).toContain("padding: 0;");
});

test("anchors collapsed sidebar chips in top chrome without squeezing workspace bodies", () => {
  const dockedEdgeCss = readStrippedCss("../styles/dockedEdge.module.css");
  const railHostCss = readStrippedCss("./rail/RailHost.module.css");
  const railCss = readStrippedCss("./rail/Rail.module.css");
  const activityBarCss = readStrippedCss("./activitybar/activitybar.module.css");
  const paneScaffoldCss = readStrippedCss("../widgets/panescaffold/panescaffold.module.css");
  const dockviewThemeCss = readStrippedCss("./dockview-theme.css");

  expect(dockedEdgeCss).toMatch(/\.chip\s*\{[^}]*position:\s*absolute;/);
  expect(dockedEdgeCss).toMatch(/\.chip\s*\{[^}]*top:\s*0;/);
  expect(dockedEdgeCss).toMatch(/\.chip\s*\{[^}]*z-index:\s*var\(--z-raised\);/);
  expect(dockedEdgeCss).toMatch(/\.chip\s*\{[^}]*padding:\s*var\(--space-3\);/);
  expect(dockedEdgeCss).not.toMatch(/\.chip\s*\{[^}]*\bmargin:/);
  expect(dockedEdgeCss).toMatch(
    /@media\s*\(any-pointer:\s*coarse\)\s*\{\s*\.chip\s*\{[^}]*padding:\s*var\(--space-2\);/,
  );

  expect(railHostCss).toMatch(/\.chipBar\s*\{[^}]*left:\s*0;/);
  expect(railCss).toMatch(
    /@media\s*\(max-width:\s*899px\),\s*\(any-pointer:\s*coarse\)\s*\{\s*\.header\s*\{[^}]*padding-top:\s*var\(--space-2\);/,
  );
  expect(activityBarCss).toMatch(/\.chipBar\s*\{[^}]*right:\s*0;/);
  expect(activityBarCss).toMatch(
    /\.sidebarMobile\s+\.head\s*\{[^}]*padding-top:\s*calc\(var\(--space-2\)\s*\+\s*env\(safe-area-inset-top,\s*0px\)\);/,
  );
  const activityStandalone = activityBarCss.match(/@media \(display-mode: standalone\) \{([\s\S]*?)\n\}/);
  expect(activityStandalone?.[1]).toMatch(/\.mobilePortal\s*\{[^}]*bottom:\s*auto;[^}]*height:\s*100vh;/);
  expect(activityStandalone?.[1]).toMatch(
    /@supports \(height: 100dvh\)[\s\S]*\.mobilePortal\s*\{[^}]*height:\s*100dvh;/,
  );

  expect(appShellCss).toMatch(
    /\.content\s*\{[^}]*--collapsed-chip-inset:\s*calc\(var\(--space-3\)\s*\*\s*2\s*\+\s*var\(--space-6\)\);/,
  );
  expect(appShellCss).toMatch(/\.content\s*\{[^}]*--collapsed-rail-leading-extra:\s*var\(--space-1\);/);
  expect(appShellCss).toMatch(/\.content\s*\{[^}]*--collapsed-rail-inset:\s*0px;/);
  expect(appShellCss).toMatch(/\.content\s*\{[^}]*--collapsed-overview-inset:\s*0px;/);
  expect(appShellCss).toMatch(
    /\.content:has\(>\s*\[data-rail-chip\]\)\s*\{[^}]*--collapsed-rail-inset:\s*calc\(\s*var\(--collapsed-chip-inset\)\s*\+\s*var\(--speaker-avatar-size\)\s*\+\s*var\(--space-2\)\s*\+\s*var\(--collapsed-rail-leading-extra\)\s*\);/,
  );
  expect(appShellCss).toMatch(
    /\.content:has\(>\s*\[data-overview-chip\]\)\s*\{[^}]*--collapsed-overview-inset:\s*var\(--collapsed-chip-inset\);/,
  );
  expect(appShellCss).toMatch(
    /@media\s*\(any-pointer:\s*coarse\)\s*\{[\s\S]*?--collapsed-chip-inset:\s*calc\(var\(--space-2\)\s*\*\s*2\s*\+\s*var\(--tap-min\)\);[\s\S]*?--collapsed-rail-leading-extra:\s*var\(--space-2\);/,
  );

  expect(paneScaffoldCss).toMatch(
    /\.header\s*\{[^}]*padding-left:\s*max\(var\(--space-5\),\s*var\(--collapsed-rail-inset,\s*0px\)\);/,
  );
  expect(paneScaffoldCss).toMatch(
    /\.header\s*\{[^}]*padding-right:\s*max\(var\(--space-5\),\s*var\(--collapsed-overview-inset,\s*0px\)\);/,
  );
  expect(paneScaffoldCss).not.toMatch(/\.body\s*\{[^}]*--collapsed-(?:rail|overview)-inset/);
  expect(paneScaffoldCss).not.toMatch(/\.footer\s*\{[^}]*--collapsed-(?:rail|overview)-inset/);
  expect(paneScaffoldCss).not.toMatch(/\.edgeFooter\s*\{[^}]*--collapsed-(?:rail|overview)-inset/);
  // Headerless panes (such as New session / Spawn) inherit a top chrome band
  // from the collapsed corner insets so Show sidebar never floats over the form.
  expect(paneScaffoldCss).toMatch(
    /\.pane:not\(:has\(>\s*\.header\)\)::before\s*\{[^}]*height:\s*min\(\s*var\(--collapsed-chip-inset,\s*0px\),\s*max\(var\(--collapsed-rail-inset,\s*0px\),\s*var\(--collapsed-overview-inset,\s*0px\)\)\s*\);/,
  );

  expect(dockviewThemeCss).toMatch(
    /\.dv-split-view-container\.dv-horizontal\s*>\s*\.dv-view-container\s*>\s*\.dv-view:not\(:first-child\)\s*\{[^}]*--collapsed-rail-inset:\s*0px;/,
  );
  expect(dockviewThemeCss).toMatch(
    /\.dv-split-view-container\.dv-horizontal\s*>\s*\.dv-view-container\s*>\s*\.dv-view:not\(:last-child\)\s*\{[^}]*--collapsed-overview-inset:\s*0px;/,
  );
  expect(dockviewThemeCss).toContain("--tap-min");
});

// Await the welcome/session panes' lazy-loaded modules ONCE up front so
// React.lazy resolves from a warm module cache - mirrors App.test.tsx's own
// beforeAll pattern for the same reason: the slow part of lazy-loading is
// the transform/import work, an awaitable completion, not something to race
// with a widened findBy deadline.
let savedCascadeLayout: string | null = null;

beforeAll(async () => {
  globalThis.ResizeObserver = StubResizeObserver;
  installLocalStorage(new MemoryStorage());
  await import("../panes/welcome/Welcome");
  await import("../panes/session/Session");
  await import("../panes/settings/Settings");
  await import("../panes/spawn/Spawn");
  await import("../panes/zoom/Zoom");
  // AppShell.tsx now React.lazy()s DockHost itself (Task 7's bundle split -
  // dockview is dead weight on the mobile path) - pre-warmed for the same
  // reason as the two panes above.
  await import("./DockHost");

  // Then render each pane once, for the React.lazy half of the cost - see
  // warmRoute (appShellTestUtils). Awaiting real completion, in a hook whose ceiling is a
  // tripwire, rather than spending it inside a test's assertion window.
  await warmRoute("/", (wait) => screen.findByText("No session open", undefined, wait));
  await warmRoute("/new", (wait) => screen.findByRole("button", { name: "Start" }, wait));
  await warmRoute("/s/local:ref_warm", (wait) => screen.findByText(/loading transcript/i, undefined, wait));
  await warmRoute("/settings/hub", (wait) => screen.findByRole("navigation", { name: "Settings sections" }, wait));

  // The six startup-cascade tests below all consume the SAME saved six-edge
  // layout - only the restore half differs per test - so the real save runs
  // ONCE here instead of six times inside the tests' own 5s windows (#4679:
  // the family rode 40-60% of the default testTimeout and struck it under
  // workstation load; the save's bytes are asserted against the same constants
  // every time, so nothing about it is test-specific). This pass also warms
  // the sessionZoom pane's lazy payload with a real render: this file pre-warms
  // every other pane type it renders, but the zoom pane is the one it renders
  // cold - each test's retype otherwise pays the zoom chunk's on-demand
  // transform plus react-dom's real-timer fallback-reveal throttle outside
  // act, both awaitable completions nobody was awaiting.
  savedCascadeLayout = await saveOrderingCascade();
});

beforeEach(() => {
  connectionStore.setState({ state: "idle", serverInfo: undefined, client: null });
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  // notifications/index.ts keeps module state (its init guard, the
  // "reconnect" detector's sawReady, the attention baseline) for every test
  // in this file, and a test that connects a client straight to "ready" arms
  // that detector. Reset and re-init before each test's own fresh connect so
  // every test starts from the state a fresh module evaluation leaves:
  // engine started, seeded from the idle connection and reset navigation
  // store above, with nothing carried over from the previous test.
  resetNotificationsForTests();
  initNotifications();
  navigationStore.setState({ mode: "v3" });
  // afterEach restores Vitest globals; recreate deterministic storage before
  // clearing it so DockHost cannot restore the prior test's layout.
  installLocalStorage(new MemoryStorage());
  localStorage.clear();
  // The settings pane's last-visited-section memory (prefs.ts's
  // lastSettingsSection) is a module-singleton field backed by this same
  // storage: rehydrate against the cleared storage, or one test's settings
  // visit picks the next test's bare-/settings landing section.
  resetPrefsStoreForTests();
  resetSettingsHostForTests();
  // The credential statuses store is a module singleton too: once a test's
  // Providers & credentials section has read it, it re-reads on every later
  // connect, so the next test's client would see an evener/auth/list it never
  // caused.
  resetAuthStatusesStoreForTests();
});

afterEach(() => {
  cleanup();
  window.history.pushState({}, "", "/");
  // The command palette store is a module singleton; reset it so one test's
  // open palette never leaks into the next.
  paletteStore.setState({ open: false, query: "" });
  // Several tests below navigate to /settings/* and mount the real
  // HubSection, whose mount effect touches settingsOverviewStore for
  // real - same module-singleton reasoning as warmRoute's own reset (appShellTestUtils).
  resetSettingsOverviewStoreForTests();
  vi.unstubAllGlobals();
});

// Literal route/restore oracle, not parseZoomParams/deriveCascadePath or a
// comparison solely against whatever saveLayout happened to serialize.
const ORDERING_CASCADE: SessionZoomParams = {
  ref: "local:step-6",
  source: { type: "session", params: { ref: "local:root" } },
  edges: [
    { ownerRef: "local:root", childRef: "local:step-1", delegateId: "edge-local:step-1" },
    { ownerRef: "local:step-1", childRef: "local:step-2", delegateId: "edge-local:step-2" },
    { ownerRef: "local:step-2", childRef: "local:step-3", delegateId: "edge-local:step-3" },
    { ownerRef: "local:step-3", childRef: "local:step-4", delegateId: "edge-local:step-4" },
    { ownerRef: "local:step-4", childRef: "local:step-5", delegateId: "edge-local:step-5" },
    { ownerRef: "local:step-5", childRef: "local:step-6", delegateId: "edge-local:step-6" },
  ],
};

const ORDERING_SAVED_PANES = [
  { id: "pane_session_1", type: "sessionZoom", params: ORDERING_CASCADE, slot: "main" },
  { id: "pane_session_2", type: "session", params: { ref: "local:neighbor" }, slot: "secondary" },
];

// Seats are per-tab runtime ownership, not saved layout geometry. Compare the
// saved/restored pane shape without them, then test seats separately.
function panesWithoutSeats<T extends { composerSeatId?: string }>(panes: readonly T[]) {
  return panes.map(({ composerSeatId: _composerSeatId, ...pane }) => pane);
}

function orderingClient() {
  const ancestry = ["local:root", "local:step-1", "local:step-2", "local:step-3", "local:step-4", "local:step-5"];
  const client = cascadeClient((ref) => {
    const index = ref === "local:step-6" ? 6 : ancestry.indexOf(ref);
    return cascadeContext(ref, index > 0 ? ancestry.slice(0, index) : []);
  });
  client.on("evener/navigation/read", navigationRead);
  client.scriptConnect(() => ({
    serverInfo: { name: "fake", version: "1" },
    protocolVersion: APPWIRE_PROTOCOL_VERSION,
    sourceId: "fake",
    features: ALL_FEATURES_OFF,
    navigation: { version: 1, generationId: "generation_test", sequence: 0, readVersions: [3] },
  }));
  return client;
}

// Prepare the saved six-edge cascade using real retype, pane registration,
// Dockview, and DockHost's synchronous final-save flush. No fabricated layout.
// Runs ONCE in beforeAll: every startup test below restores these same bytes,
// so the mount/save cycle belongs to the file's warm-up (60s hook budget),
// not inside each test's own 5s window. Returns the saved layout bytes.
async function saveOrderingCascade(): Promise<string> {
  const client = orderingClient();
  connectionStore.getState().connect(client);
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:root" });
  const view = await act(async () =>
    render(
      <ClientProvider client={client}>
        <MotionProvider>
          <DockHost />
        </MotionProvider>
      </ClientProvider>,
    ),
  );
  await screen.findByRole("heading", { name: "local:root" });
  await act(async () => {
    workspaceStore.getState().openPane("session", { ref: "local:neighbor" }, { slot: "secondary" });
    workspaceStore.getState().focusPane(sourceId);
  });
  await act(async () => {
    const source = workspaceStore.getState().panes.find((pane) => pane.id === sourceId);
    if (!source) throw new Error("Missing legacy cascade source pane");
    expect(workspaceStore.getState().retypePane(source, "sessionZoom", ORDERING_CASCADE)).toBe(true);
  });
  await screen.findAllByTestId("cascade-column");
  expect(panesWithoutSeats(workspaceStore.getState().panes)).toEqual(ORDERING_SAVED_PANES);
  expect(workspaceStore.getState().focusedPaneId).toBe("pane_session_1");
  view.unmount();
  const raw = localStorage.getItem(LAYOUT_KEY);
  if (raw === null) throw new Error("Missing real six-edge saved layout");
  expect(JSON.parse(raw).panels.pane_session_1.params).toEqual({
    paneType: "sessionZoom",
    paneParams: ORDERING_CASCADE,
  });
  resetWorkspaceStoreForTests();
  resetThreadsStoreForTests();
  resetNavigationStoreForTests();
  connectionStore.setState({ client: null, state: "idle" });
  return raw;
}

test.each([
  { order: "completed-placement-before-restoration", routeRef: "local:root" },
  { order: "restoration-before-location", routeRef: "local:root" },
  { order: "cached-location-with-warm-host", routeRef: "local:root" },
  { order: "completed-placement-before-restoration", routeRef: "local:different-root" },
  { order: "restoration-before-location", routeRef: "local:different-root" },
  { order: "cached-location-with-warm-host", routeRef: "local:different-root" },
] as const)("startup $order respects route $routeRef against a saved six-edge cascade", async ({ order, routeRef }) => {
  const client = orderingClient();
  const reply = deferred<void>();
  const requested = deferred<void>();
  const restored = deferred<void>();
  const witnesses: { event: string; panes?: unknown; focusedPaneId?: string | null }[] = [];
  const unsubscribeWorkspace = workspaceStore.subscribe((state, previous) => {
    if (state.panes === previous.panes) return;
    witnesses.push({ event: "workspace", panes: state.panes, focusedPaneId: state.focusedPaneId });
    if (state.mainPane()?.type === "sessionZoom") {
      witnesses.push({ event: "restored" });
      restored.resolve();
    }
  });
  const unsubscribeNavigation = navigationStore.subscribe((state) => {
    const location = state.resources.get(keyID({ kind: "location", ref: routeRef }));
    if (location?.data && !location.loading && !location.stale && !witnesses.some((w) => w.event === "location-ready"))
      witnesses.push({ event: "location-ready" });
  });
  class StartupStorage extends MemoryStorage {
    override getItem(key: string): string | null {
      if (key === LAYOUT_KEY) {
        witnesses.push({ event: "layout-read", panes: workspaceStore.getState().panes });
      }
      return super.getItem(key);
    }
  }
  // Copy the exact saved bytes into the observed external storage root.
  const saved = savedCascadeLayout;
  if (saved === null) throw new Error("Missing saved startup fixture");
  const storage = new StartupStorage();
  storage.setItem(LAYOUT_KEY, saved);
  installLocalStorage(storage);
  client.on("evener/navigation/read", async (params) => {
    if (params.resource === "location" && params.ref === routeRef) {
      requested.resolve();
      await reply.promise;
    }
    return navigationRead(params);
  });
  function PlacementCommitWitness() {
    // Child passive effects precede this parent effect. With the real fresh
    // lazy payload still suspended, AppShell has completed its route effect,
    // while DockHost has not yet mounted or read storage. This observes only.
    useEffect(() => {
      if (order !== "completed-placement-before-restoration") return;
      const location = navigationStore.getState().resources.get(keyID({ kind: "location", ref: routeRef }));
      expect(location?.data).toMatchObject({ ref: routeRef, top_level_ref: routeRef, top_level: true });
      expect(location?.loading).toBe(false);
      expect(location?.stale).toBe(false);
      expect(panesWithoutSeats(workspaceStore.getState().panes)).toEqual([
        { id: "pane_session_1", type: "session", params: { ref: routeRef }, slot: "main" },
      ]);
      expect(workspaceStore.getState().focusedPaneId).toBe("pane_session_1");
      expect(getDockviewApi()).toBeNull();
      expect(witnesses.some((w) => w.event === "layout-read" || w.event === "restored")).toBe(false);
      witnesses.push({ event: "placement-commit" });
    }, []);
    return <AppShell client={client} />;
  }
  try {
    const initialized = await client.connect();
    initNavigation(client, initialized);
    window.history.pushState({}, "", `/s/${encodeURIComponent(routeRef)}`);
    const releaseWarmPlacement =
      order !== "restoration-before-location" && navigationStore.getState().retainLocation(routeRef);
    if (order !== "restoration-before-location") {
      reply.resolve();
      // A real cached server location, not installLocation or a workspace seed.
      await navigationStore.getState().lookupLocation(routeRef);
    }
    if (order === "completed-placement-before-restoration") resetDockChunkForTests();
    await act(async () => render(<PlacementCommitWitness />));
    if (releaseWarmPlacement) releaseWarmPlacement();
    await restored.promise;
    if (order === "restoration-before-location") {
      await requested.promise;
      expect(panesWithoutSeats(workspaceStore.getState().panes)).toEqual(ORDERING_SAVED_PANES);
      expect(workspaceStore.getState().focusedPaneId).toBe("pane_session_1");
      expect(getDockviewApi()?.activePanel?.id).toBe("pane_session_1");
      await act(async () => {
        reply.resolve();
        // Joins the actual in-flight server read and its store publication.
        await navigationStore.getState().lookupLocation(routeRef);
      });
    }
    const events = witnesses.map((witness) => witness.event);
    expect(events.indexOf("location-ready")).toBeGreaterThanOrEqual(0);
    expect(events.indexOf("layout-read")).toBeGreaterThanOrEqual(0);
    expect(events.indexOf("restored")).toBeGreaterThan(events.indexOf("layout-read"));
    if (order !== "restoration-before-location") {
      expect(events.indexOf("location-ready")).toBeLessThan(events.indexOf("layout-read"));
      const layoutReadPanes = witnesses.find((w) => w.event === "layout-read")?.panes;
      expect(panesWithoutSeats(Array.isArray(layoutReadPanes) ? layoutReadPanes : [])).toEqual([
        { id: "pane_session_1", type: "session", params: { ref: routeRef }, slot: "main" },
      ]);
      if (order === "completed-placement-before-restoration") {
        expect(events.indexOf("placement-commit")).toBeGreaterThan(events.indexOf("location-ready"));
        expect(events.indexOf("placement-commit")).toBeLessThan(events.indexOf("layout-read"));
      } else {
        expect(events).not.toContain("placement-commit");
      }
    } else {
      expect(events.indexOf("restored")).toBeLessThan(events.indexOf("location-ready"));
      expect(witnesses.find((w) => w.event === "layout-read")?.panes).toEqual([]);
    }
    if (routeRef === "local:different-root") {
      expect(panesWithoutSeats(workspaceStore.getState().panes)).toEqual([
        { id: "pane_session_3", type: "session", params: { ref: "local:different-root" }, slot: "main" },
      ]);
      expect(workspaceStore.getState().focusedPaneId).toBe("pane_session_3");
      expect(getDockviewApi()?.activePanel?.id).toBe("pane_session_3");
      expect(screen.queryByTestId("cascade-column")).toBeNull();
      expect(await screen.findByRole("heading", { name: "local:different-root" })).toBeTruthy();
      expect(window.location.pathname).toBe("/s/local%3Adifferent-root");
    } else {
      expect(
        panesWithoutSeats(workspaceStore.getState().panes),
        `Startup witnesses: ${JSON.stringify(witnesses)}`,
      ).toEqual(ORDERING_SAVED_PANES);
      expect(workspaceStore.getState().focusedPaneId).toBe("pane_session_1");
      expect(getDockviewApi()?.activePanel?.id).toBe("pane_session_1");
      await screen.findAllByTestId("cascade-column");
      expect(screen.getAllByTestId("cascade-column").map((column) => column.getAttribute("data-scope-ref"))).toEqual([
        "local:step-5",
        "local:step-6",
      ]);
      expect(screen.getAllByTestId("cascade-spine").map((spine) => spine.getAttribute("data-scope-ref"))).toEqual([
        "local:root",
        "local:step-1",
        "local:step-2",
        "local:step-3",
        "local:step-4",
      ]);
      expect(screen.getByRole("heading", { name: "local:neighbor" })).toBeTruthy();
      expect(window.location.pathname).toBe("/s/local%3Aroot");
    }
  } finally {
    reply.resolve();
    unsubscribeWorkspace();
    unsubscribeNavigation();
    cleanup();
    resetActivitySidebarStoreForTests();
    resetNavigationStoreForTests();
    resetThreadsStoreForTests();
    connectionStore.setState({ client: null, state: "idle" });
  }
});

test("a real session URL wins over an Activity-only saved layout", async () => {
  const client = navClient();
  client.on("thread/read", ({ ref }) => activityDetailsThread(ref));
  client.on("thread/unsubscribe", () => ({}));
  client.on("evener/thread/activity/read", answerActivityRead);
  connectionStore.getState().connect(client);
  const retired = workspaceStore.getState().openPane("session", { ref: "local:saved" });
  const saved = render(
    <ClientProvider client={client}>
      <DockHost />
    </ClientProvider>,
  );
  await waitFor(() => expect(document.querySelector('[data-pane-scaffold="session:local:saved"]')).toBeTruthy());
  saved.unmount();
  const raw = localStorage.getItem(LAYOUT_KEY);
  if (raw === null) throw new Error("Expected a real saved Dockview layout");
  const layout = JSON.parse(raw) as { panels: Record<string, { params?: unknown }> };
  const pane = layout.panels[retired];
  if (!pane) throw new Error(`Missing saved pane ${retired}`);
  pane.params = { paneType: "sessionActivity", paneParams: { ref: "local:saved" } };
  localStorage.setItem(LAYOUT_KEY, JSON.stringify(layout));
  resetWorkspaceStoreForTests();
  resetThreadsStoreForTests();
  window.history.pushState({}, "", "/s/local:routed");
  installLocationForRoute("local:routed");
  await act(async () => {
    render(<AppShell client={client} />);
  });
  await waitFor(() =>
    expect(workspaceStore.getState().panes).toEqual([
      expect.objectContaining({ type: "session", params: { ref: "local:routed" }, slot: "main" }),
    ]),
  );
  expect(document.querySelector('[data-pane-scaffold="session:local:routed"]')).toBeTruthy();
  expect(screen.queryByText("No session open")).toBeNull();
  expect(screen.queryByText("Couldn't load the workspace")).toBeNull();
  const methods = client.calls.map((call) => call.method);
  for (const mutation of [
    "evener/session/delete",
    "evener/project/delete",
    "evener/archive/set",
    "thread/shutdown",
    "evener/thread/forceStop",
  ]) {
    expect(methods).not.toContain(mutation);
  }
});

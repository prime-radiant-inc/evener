import type { NavigationSessionLocation } from "@evener/appwire-client";
import { makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import {
  activityChangedNotification,
  navigationInvalidatedNotification,
} from "@evener/appwire-client/testing/notifications";
import { subagentResumedFinishedNotification } from "@evener/appwire-client/testing/subagentWireFixtures";
import { act, cleanup, renderHook, render as renderUI, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ComponentProps, ReactElement } from "react";
import { lazy, Profiler } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { MotionProvider } from "../../../motion";
import { ActivitySidebar } from "../../../shell/activitybar/ActivitySidebar";
import {
  activitySidebarStore,
  resetActivitySidebarStoreForTests,
} from "../../../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../../../shell/clientContext";
import { resetFocusedActivityScopeForTests } from "../../../shell/focusedSession";
import { OverviewToggleHost } from "../../../shell/overviewToggleHost";
import { closePalette, paletteStore } from "../../../shell/palette/paletteController";
import { PaneDocumentContext } from "../../../shell/paneDocument";
import { registerPaneForTests } from "../../../shell/paneRegistry";
import { setSessionArchived } from "../../../shell/rail/actions";
import { SinglePaneContext } from "../../../shell/singlePane";
import { LANDSCAPE_PHONE_QUERY, resetMobileViewportForTests } from "../../../shell/useIsMobile";
import { type OpenPaneRecord, resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { setCacheChannelFactoryForTests } from "../../../stores/cacheLifetime";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { selectSessionArchived } from "../../../stores/navigation/selectors";
import * as navigationModule from "../../../stores/navigation/store";
import { navigationStore, resetNavigationStoreForTests } from "../../../stores/navigation/store";
import {
  resetOutlineTranscriptSyncForTests,
  setOutlineArchivedReader,
  setTranscriptCachePortForTests,
} from "../../../stores/outlineTranscriptSync";
import { sessionActivitySnapshot, settleSessionActivityForTests } from "../../../stores/sessionActivity";
import { activityClient, activitySummary } from "../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { MemoryTranscriptCachePort } from "../../../stores/transcriptCachePort";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../../stores/transcriptDisplay";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../../threadTestUtils";
import { Toast } from "../../../widgets";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds } from "../../../widgets/toast/toastTestUtils";
import type { SessionZoomParams } from "../../zoom/intent";
import { flushPendingTurnsProjectionForTests } from "../composer/queue/testing/flushPendingTurnsProjection";
import { resetFindRequestsForTests, useFindRequest } from "../find/findRequest";
import { FAKE_CLOCK_ONLY, readResponse } from "../sessionTestUtils";
import { settleActivityDiscovery } from "../testing/activityDiscovery";
import { installMobileViewport } from "../testing/mobileViewport";
import "../../sessionPanels";
import { type SessionChromePlacement, SessionChrome as SessionChromeView } from "./SessionChrome";
import { DesktopOverviewButton, SessionInspectionActions } from "./SessionInspectionActions";

function emptyActivityTree() {
  return {
    revision: 1,
    root: {
      sessionId: "sess_root",
      ref: "ref_root",
      label: "Root session",
      aggregate: "completed",
      counts: { active: 0, failed: 0, completed: 0, complete: true },
      entries: [],
      branch: {},
    },
  };
}

function locationWithSession(ref: string): NavigationSessionLocation {
  return {
    generation_id: "generation_test",
    revision: 1,
    ref,
    top_level_ref: ref,
    top_level: true,
    tier: "current",
    session: {
      ref,
      host_id: "local",
      session_id: `sess_${ref}`,
      title: `Session ${ref}`,
      project: "",
      state: "idle",
      kind: "session",
      live: true,
      children: [],
    },
  };
}
function installLocation(data: NavigationSessionLocation): void {
  const key = { kind: "location", ref: data.ref } as const;
  navigationStore.setState({
    mode: "v3",
    clientGenerationID: "generation_test",
    resources: new Map([
      [
        keyID(key),
        {
          key,
          data,
          loadedRevision: 1,
          targetRevision: null,
          forceToken: 0,
          etag: "etag",
          loading: false,
          stale: false,
          error: null,
          generationID: "generation_test",
        },
      ],
    ]),
  });
}

function setLocation(
  ref: string,
  sessionOverrides: Partial<NonNullable<NavigationSessionLocation["session"]>> = {},
): void {
  const data = locationWithSession(ref);
  if (data.session) Object.assign(data.session, sessionOverrides);
  installLocation(data);
}

class ArchiveRecordingPort extends MemoryTranscriptCachePort {
  readonly calls: Array<{ refs: readonly string[]; archived: boolean }> = [];
  override async setSessionArchived(_hubScope: string, refs: readonly string[], archived: boolean): Promise<void> {
    this.calls.push({ refs, archived });
  }
}

function installSettledArchiveReader(): void {
  setOutlineArchivedReader((ref) => selectSessionArchived(ref, navigationStore.getState()));
}

let chromeClient = new FakeClient("ready");

function SessionChrome(props: ComponentProps<typeof SessionChromeView>) {
  return (
    <ClientProvider client={chromeClient}>
      <SessionChromeView {...props} />
    </ClientProvider>
  );
}

function connectFakeClient(): FakeClient {
  const fake = activityClient();
  chromeClient = fake;
  connectionStore.getState().connect(fake);
  return fake;
}

function render(ui: ReactElement) {
  const client = connectionStore.getState().client ?? new FakeClient("ready");
  return renderUI(ui, { wrapper: ({ children }) => <ClientProvider client={client}>{children}</ClientProvider> });
}

function renderWithToast(ui: ReactElement) {
  const client = connectionStore.getState().client ?? new FakeClient("ready");
  return renderUI(
    <ClientProvider client={client}>
      {ui}
      <Toast />
    </ClientProvider>,
  );
}

beforeEach(() => {
  chromeClient = new FakeClient("ready");
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  resetTranscriptDisplayStoreForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  resetFindRequestsForTests();
  resetActivitySidebarStoreForTests();
  resetFocusedActivityScopeForTests();
  resetOutlineTranscriptSyncForTests();
  resetThreadsStoreForTests();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  // @ts-expect-error no test's viewport outlives it; individual mobile
  // tests install the narrow viewport explicitly.
  delete window.matchMedia;
});

// Wave 5 T1 carved this slot as an empty placeholder ("renders nothing (T1
// placeholder - T5 fills this in)"); this file supersedes that pin now that
// T5 has actually filled it in - see this stream's own report for the
// commit range. SessionChrome's own contract stays exactly what T1 locked
// (`{ ref: string }`, nothing else) - every real prop (model, capabilities,
// ...) is read from the threads store internally, the same way every other
// pane-level component in this app does.

test("renders nothing for a ref with no tracked model yet (defensive - Session.tsx never mounts this before hydration in practice)", () => {
  const { container } = render(<SessionChrome ref="untracked_ref" />);
  expect(container.firstChild).toBeNull();
});

test("the work-time readout advances on its own clock without waiting for activity", async () => {
  vi.useFakeTimers(FAKE_CLOCK_ONLY);
  const clockStart = 1_800_000_000_000;
  vi.setSystemTime(clockStart);
  const ref = "local:ref_clock";
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse(ref, {
      status: { type: "active" },
      evener: {
        ref,
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        workMillis: 30_000,
        activeTurnStartedAt: clockStart - 10_000,
      },
    }),
  );
  await threadsStore.getState().ensureThread(ref);
  setLocation(ref);
  const other = locationWithSession("local:ref_elsewhere");
  let unrelatedReads = 0;
  navigationStore.setState((state) => {
    const resources = new Map(state.resources);
    const current = resources.get(keyID({ kind: "location", ref }));
    if (!current) throw new Error("Missing session location");
    const key = { kind: "location", ref: other.ref } as const;
    resources.set(keyID(key), {
      ...current,
      key,
      get data() {
        unrelatedReads++;
        return other;
      },
    });
    return { resources };
  });
  unrelatedReads = 0;
  render(<SessionChromeView ref={ref} placement="composer" />);
  const workTime = () => Number.parseInt(screen.getByTestId("status-row-work-time").textContent ?? "", 10);
  expect(workTime()).toBe(40);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1_000);
  });
  expect(workTime()).toBe(41);
  expect(unrelatedReads).toBe(0);
});

test("composes the status row and the session menu once the ref's thread is tracked", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_a");

  render(<SessionChrome ref="ref_a" />);
  await settleActivityDiscovery("ref_a");

  // Status row: model chip.
  expect(screen.getByTestId("model-switch-value").textContent).toBe("anthropic/claude-sonnet-4-5");
  // Session menu trigger.
  expect(screen.getByRole("button", { name: /session actions/i })).toBeTruthy();
});

test("composer placement renders one ordered inline status and actions cluster without footer-only controls", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse("ref_composer", {
      evener: {
        ref: "ref_composer",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        goal: { status: "active", iterations: 2 },
        contextUsed: 64_000,
        contextWindow: 128_000,
        contextPressure: 0.5,
        reasoningEffort: "medium",
        reasoningEffortLevels: ["low", "medium", "high"],
        supportsReasoning: true,
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_composer");

  render(<SessionChrome ref="ref_composer" placement="composer" />);
  await settleActivityDiscovery("ref_composer");

  const cluster = screen.getByTestId("session-chrome-inline");
  const statusContainer = within(cluster).getByTestId("session-chrome-inline-status");
  const statusRow = within(cluster).getByTestId("status-row");
  const identity = within(cluster).getByTestId("status-row-identity");
  const context = within(cluster).getByTestId("status-row-context");
  const modelTrigger = within(identity).getByTestId("model-switch-trigger");
  const actions = within(cluster).getByRole("button", { name: "Session actions" });
  expect(within(identity).getByRole("combobox", { name: "Reasoning effort" })).toBeTruthy();
  expect(statusRow.contains(identity)).toBe(true);
  expect(identity.contains(context)).toBe(true);
  expect(identity.contains(modelTrigger)).toBe(true);
  expect(cluster.children).toHaveLength(2);
  expect(cluster.children[0]).toBe(statusContainer);
  expect(statusContainer.contains(statusRow)).toBe(true);
  expect(statusContainer.contains(actions)).toBe(false);
  expect(cluster.children[1]?.contains(actions)).toBe(true);
  expect(context.compareDocumentPosition(modelTrigger) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(identity.compareDocumentPosition(actions) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(screen.getAllByTestId("status-row")).toHaveLength(1);
  expect(screen.getAllByRole("button", { name: "Session actions" })).toHaveLength(1);
  expect(screen.queryByTestId("session-chrome")).toBeNull();
  expect(within(cluster).queryByTestId("session-chrome-cadence")).toBeNull();
  // The goal chip is gone entirely (Jesse's 2026-09-28 design ruling, "drop
  // goal inline in the composer", taken to its conclusion by deleting the
  // production-dead GoalControl): the goal objective stays visible and
  // editable through the composer's own CurrentWork goal row and its inline
  // /goal built-in.
  expect(screen.queryByTestId("goal-chip-trigger")).toBeNull();
  expect(screen.queryByTestId("goal-compact-trigger")).toBeNull();
});

// The composer's narrow layout relocates Stop into this menu (Jesse's
// 2026-09-28 ruling on the #1339 phone-width wrap), and the phone's
// collapsed row makes its menu placement the phone's only session menu while
// the composer rests - SessionMenu's own header contract keeps Stop there at
// every width. Steer stays in the composer row, so only a folded row with
// queued work puts it here. Both composer-row mounts carry the verbs;
// the footer mount and the notLoaded menu mount (which passes no turnVerbs)
// share SessionMenu with the rail, where no draft exists for Steer to send.
test("turn verbs ride both composer row mounts' menus and no other mount's", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_turn"));
  await threadsStore.getState().ensureThread("ref_turn");
  const turnVerbs = {
    stop: { onSelect: () => {} },
    steer: { onSelect: () => {} },
  };

  const openMenu = async () => {
    await user.click(screen.getByRole("button", { name: /session actions/i }));
  };
  const expectVerbsInMenu = async () => {
    expect(screen.getByRole("menuitem", { name: "Stop" })).toBeTruthy();
    expect(screen.getByRole("menuitem", { name: "Steer" })).toBeTruthy();
    cleanup();
  };
  const expectNoTurnVerbs = async (placement?: SessionChromePlacement, verbs?: typeof turnVerbs) => {
    render(<SessionChromeView ref="ref_turn" placement={placement} turnVerbs={verbs} />);
    await openMenu();
    expect(screen.queryByRole("menuitem", { name: "Stop" })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: "Steer" })).toBeNull();
    cleanup();
  };

  render(<SessionChromeView ref="ref_turn" placement="composer" turnVerbs={turnVerbs} />);
  await openMenu();
  await expectVerbsInMenu();

  // The phone's collapsed row: the menu placement with the verbs supplied.
  render(<SessionChromeView ref="ref_turn" placement="menu" turnVerbs={turnVerbs} />);
  await openMenu();
  await expectVerbsInMenu();

  // The notLoaded menu mount supplies no verbs, and the footer mount never
  // carries them even when handed them: both share SessionMenu with the
  // rail, where no draft exists for Steer to send.
  await expectNoTurnVerbs("menu");
  await expectNoTurnVerbs(undefined, turnVerbs);
});

test("default placement preserves the standalone session chrome presentation", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_footer"));
  await threadsStore.getState().ensureThread("ref_footer");

  render(<SessionChrome ref="ref_footer" />);
  await settleActivityDiscovery("ref_footer");

  expect(screen.getByTestId("session-chrome")).toBeTruthy();
  expect(screen.queryByTestId("session-chrome-inline")).toBeNull();
});

test("status row has no inline pane buttons; inspection offers Overview without Details", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");

  render(<SessionChrome ref="ref_a" />);
  await settleActivityDiscovery("ref_a");

  expect(screen.queryByRole("button", { name: "Details" })).toBeNull();
  expect(screen.queryByRole("button", { name: /Tasks/ })).toBeNull();
  expect(screen.queryByRole("button", { name: /Activity/ })).toBeNull();
  expect(screen.queryByRole("button", { name: "Notes" })).toBeNull();

  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.getByRole("menuitem", { name: /Overview/ })).toBeTruthy();
  expect(screen.queryByRole("menuitem", { name: "Details" })).toBeNull();
  expect(screen.queryByRole("menuitem", { name: /Activity/ })).toBeNull();
  expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
  expect(screen.queryByRole("menuitem", { name: "Notes" })).toBeNull();
});

test.each(["idle", "active", "ended", "closed", "notLoaded"] as const)(
  "Notes is absent from the menu for supported %s sessions",
  async (status) => {
    const user = userEvent.setup();
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse("ref_notes", {
        status: { type: status },
        evener: {
          ref: "ref_notes",
          capabilities: CAPABILITIES,
          queue: { revision: 0 },
          humanNote: "human read sentinel",
          agentNote: "agent read sentinel",
          sessionUrls: [{ id: "u1", url: "https://notes.test/read", label: "reference sentinel" }],
        },
      }),
    );
    await threadsStore.getState().ensureThread("ref_notes");

    // Saved notLoaded sessions mount the menu-only placement, not the composer.
    render(<SessionChrome ref="ref_notes" placement={status === "notLoaded" ? "menu" : "composer"} />);
    await user.click(screen.getByRole("button", { name: "Session actions" }));
    expect(screen.queryByRole("menuitem", { name: "Notes" })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
  },
);

test("SessionChrome keeps its actions-menu tasks entry count-free", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse("ref_outcomes", {
      evener: {
        ref: "ref_outcomes",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        tasks: { total: 7, done: 1, cancelled: 5, remaining: 1 },
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_outcomes");

  render(<SessionChrome ref="ref_outcomes" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: "Tasks" })).toBeNull();
});

test("SessionChrome keeps the menu entry count-free even when an outcome is omitted", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse("ref_remaining", {
      evener: {
        ref: "ref_remaining",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        tasks: { total: 7, done: 1, remaining: 5 },
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_remaining");

  render(<SessionChrome ref="ref_remaining" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: "Tasks" })).toBeNull();
});

test("Session actions offers Find as soon as the mounted menu has room for its row", async ({ onTestFinished }) => {
  vi.useFakeTimers(FAKE_CLOCK_ONLY);
  onTestFinished(() => {
    vi.unstubAllGlobals();
  });
  const short = Object.assign(new EventTarget(), { matches: true });
  vi.stubGlobal("innerHeight", 460);
  vi.stubGlobal("matchMedia", (query: string) => (query === "(max-height: 479px)" ? short : { matches: false }));
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_find"));
  await threadsStore.getState().ensureThread("ref_find");
  const asked = renderHook(() => useFindRequest("ref_find", "p1"));
  render(<SessionChrome ref="ref_find" paneId="p1" placement="composer" />);
  await settleActivityDiscovery("ref_find");

  await user.click(screen.getByRole("button", { name: "Session actions" }));
  const compactRows = screen.getAllByRole("menuitem").length;
  await user.keyboard("{Escape}");
  await act(async () => {
    vi.stubGlobal("innerHeight", 520);
    window.dispatchEvent(new Event("resize"));
    short.matches = false;
    short.dispatchEvent(Object.assign(new Event("change"), { matches: false }));
    await vi.advanceTimersByTimeAsync(1_000);
  });
  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(screen.getAllByRole("menuitem")).toHaveLength(compactRows + 1);
  await user.click(screen.getByRole("menuitem", { name: /find/i }));
  expect(asked.result.current).toBeDefined();
});

test("the desktop edge owns the same Overview button across open and close", async () => {
  const user = userEvent.setup();
  const host = document.createElement("div");
  render(
    <OverviewToggleHost.Provider value={host}>
      <SessionInspectionActions sessionRef="ref_edge" paneId="pane_edge" />
    </OverviewToggleHost.Provider>,
  );
  expect(screen.queryByRole("button", { name: "Find in session" })).toBeNull();
  const toggle = host.querySelector("button");
  if (!toggle) throw new Error("missing edge toggle");
  await user.click(toggle);
  expect(toggle.getAttribute("aria-pressed")).toBe("true");
  await user.click(toggle);
  expect(toggle.getAttribute("aria-pressed")).toBe("false");
  expect(host.firstElementChild).toBe(toggle);
});

test("detached panes keep direct Find without a Sessions rail", () => {
  render(
    <PaneDocumentContext.Provider value={document.implementation.createHTMLDocument()}>
      <SessionInspectionActions sessionRef="pop" paneId="pop-pane" />
    </PaneDocumentContext.Provider>,
  );
  expect(screen.getByRole("button", { name: "Find in session" })).toBeTruthy();
});

test("desktop shares without a Sessions rail keep direct Find", async () => {
  const asked = renderHook(() => useFindRequest("shared", "share-pane"));
  render(
    <SinglePaneContext.Provider value={true}>
      <SessionInspectionActions sessionRef="shared" paneId="share-pane" />
    </SinglePaneContext.Provider>,
  );
  await userEvent.setup().click(screen.getByRole("button", { name: "Find in session" }));
  expect(asked.result.current?.target).toBe("share-pane");
});

test("desktop header supplies only the conversation-scoped Overview toggle", () => {
  render(<SessionInspectionActions sessionRef="ref_header_order" paneId="pane_header_order" />);
  const overview = screen.getByRole("button", { name: "Show Overview" });
  expect(screen.getAllByRole("button")).toEqual([overview]);
  expect(overview.getAttribute("data-pane-id")).toBe("pane_header_order");
  expect(overview.getAttribute("aria-pressed")).toBe("false");
});

test("the main header keeps the only desktop Overview toggle when an inspector opens", async () => {
  const user = userEvent.setup();
  const params: SessionZoomParams = {
    ref: "child",
    source: { type: "session", params: { ref: "parent" } },
    edges: [{ ownerRef: "parent", childRef: "child", delegateId: "d1" }],
  };
  workspaceStore.setState({
    focusedPaneId: "parent-pane",
    panes: [
      { id: "parent-pane", type: "session", params: { ref: "parent" }, slot: "main" },
      { id: "child-pane", type: "sessionZoom", params, slot: "secondary" },
    ],
  });
  render(
    <>
      <SessionInspectionActions sessionRef="parent" paneId="parent-pane" ownerName="Receipt audit" />
      <DesktopOverviewButton sessionRef="child" paneId="child-pane" ownerName="round-up" />
    </>,
  );
  const toggle = screen.getByRole("button", { name: "Show Overview for round-up" });
  expect(toggle.getAttribute("data-pane-id")).toBe("parent-pane");
  expect(toggle.textContent).toBe("");
  expect(toggle.title).toBe("Show Overview for round-up");
  await user.click(toggle);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: "child" });
  expect(toggle.getAttribute("aria-pressed")).toBe("true");
  act(() => activitySidebarStore.getState().openFor("parent", "jobs", undefined, "parent-pane"));
  expect(screen.getByRole("button", { name: "Hide Overview for Receipt audit" })).toBe(toggle);
  await user.click(toggle);
  expect(activitySidebarStore.getState().open).toBe(false);
  expect(toggle.title).toBe("Show Overview for Receipt audit");
  expect(toggle.textContent).toBe("");
  act(() => activitySidebarStore.getState().selectOwner("child"));
  expect(toggle.title).toBe("Show Overview for round-up");
  expect(activitySidebarStore.getState().open).toBe(false);
  expect(screen.queryByRole("button", { name: "Choose Overview target" })).toBeNull();
  await user.click(toggle);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: "child" });
});

test("a file covering an agent keeps its Jobs tab available from the session toggle", async () => {
  const user = userEvent.setup();
  const params: SessionZoomParams = {
    ref: "child",
    source: { type: "session", params: { ref: "parent" } },
    edges: [{ ownerRef: "parent", childRef: "child", delegateId: "d1" }],
  };
  workspaceStore.setState({
    focusedPaneId: "file",
    panes: [
      { id: "parent-pane", type: "session", params: { ref: "parent" }, slot: "main" },
      { id: "child-pane", type: "sessionZoom", params, slot: "secondary" },
      { id: "file", type: "doc", params: {}, slot: "secondary" },
    ],
  });
  activitySidebarStore.getState().openFor("child", "jobs", undefined, "child-pane");
  render(<DesktopOverviewButton sessionRef="parent" paneId="parent-pane" />);
  const toggle = screen.getByRole("button", { name: /Hide Overview/ });
  await user.click(toggle);
  await user.click(toggle);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: "child", tab: "jobs" });
});

test("the phone header pairs Command-K Search with Overview opening the tabbed inspector directly on About", async ({
  onTestFinished,
}) => {
  closePalette();
  onTestFinished(installMobileViewport());
  const ref = "local:phone_sheet";
  const paneId = "pane_phone_sheet";
  const cwd = "/tmp/overview-project";
  const branch = "fixture-overview-branch";
  const repo = "team/phone-ui";
  const link = "https://example.com/docs";
  const goal = { objective: "Review the recorded fixture", status: "blocked", iterations: 2 };
  const user = userEvent.setup();
  const asked = renderHook(() => useFindRequest(ref, paneId));
  const fake = connectFakeClient();
  fake.on("evener/git/head", ({ includeOrigin }) => ({
    head: branch,
    originUrl: includeOrigin ? `https://git.example/${repo}.git` : undefined,
  }));
  fake.on("evener/tasks/list", () => ({ data: [] }));
  fake.on("thread/read", () =>
    readResponse(ref, {
      cwd,
      evener: {
        ref,
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        goal,
        tasks: { total: 0, done: 0 },
        sessionUrls: [{ id: "u1", url: link, label: "Example", addedBy: "human", addedAt: 7 }],
      },
    }),
  );
  workspaceStore.setState({
    panes: [{ id: paneId, type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: paneId,
  });
  const panes = workspaceStore.getState().panes;
  await threadsStore.getState().ensureThread(ref);
  render(
    <MotionProvider>
      <SessionInspectionActions sessionRef={ref} paneId={paneId} />
      <ActivitySidebar mobile />
    </MotionProvider>,
  );

  const search = screen.getByRole("button", { name: "Search" });
  const entry = screen.getByRole("button", { name: "Overview" });
  expect(search.compareDocumentPosition(entry) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  // Even when a browser suppresses mousedown focus on buttons (Safari), clicking
  // Search focuses the button with preventScroll before opening the palette.
  search.addEventListener("mousedown", (event) => event.preventDefault());
  await user.click(search);
  expect(document.activeElement).toBe(search);
  expect(paletteStore.getState()).toMatchObject({ open: true, query: "", searchFirst: true });
  expect(asked.result.current).toBeUndefined();
  act(() => closePalette());

  // Even when a browser suppresses mousedown focus on buttons, clicking
  // Overview opens the unified sidebar directly on About and restores focus
  // back to the header trigger on Escape.
  entry.addEventListener("mousedown", (event) => event.preventDefault());
  await user.click(entry);
  const sidebar = await screen.findByTestId("activity-sidebar");
  expect(screen.getAllByRole("dialog", { name: "Overview" })).toEqual([sidebar]);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref, tab: "about" });
  expect(within(sidebar).getByTestId("session-details-model")).toBeTruthy();
  expect(within(sidebar).getByTestId("session-details-goal").textContent).toContain(goal.objective);
  expect(within(sidebar).getByTestId("session-details-goal-status").textContent).toBe(goal.status);
  expect((await within(sidebar).findByTestId("session-details-branch")).textContent).toContain(branch);
  expect(within(sidebar).getByTestId("session-details-repo").textContent).toBe(repo);
  expect(fake.calls.find((call) => call.method === "evener/git/head")?.params).toEqual({ cwd, includeOrigin: true });
  await user.click(within(sidebar).getByRole("tab", { name: /^Links/ }));
  const savedLink = await within(sidebar).findByTestId("about-link-u1");
  expect(savedLink.getAttribute("href")).toBe(link);

  await user.click(within(sidebar).getByRole("tab", { name: /^Tasks/ }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref, tab: "tasks" });
  await waitFor(() => expect(fake.calls.find((call) => call.method === "evener/tasks/list")?.params).toEqual({ ref }));
  expect(workspaceStore.getState().panes).toEqual(panes);
  await user.keyboard("{Escape}");
  await waitFor(() => expect(document.activeElement).toBe(entry));
});

test("landscape phone reaches the current session's goal through the header Overview control", async ({
  onTestFinished,
}) => {
  const restoreViewport = installMobileViewport(LANDSCAPE_PHONE_QUERY);
  resetMobileViewportForTests();
  onTestFinished(() => {
    restoreViewport();
    resetMobileViewportForTests();
  });

  const ref = "local:duo_landscape_goal";
  const paneId = "pane_duo_landscape_goal";
  const goal = { objective: "Verify Duo landscape goal", status: "blocked", iterations: 1 };
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse(ref, {
      evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 }, goal },
    }),
  );
  workspaceStore.setState({
    panes: [{ id: paneId, type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: paneId,
  });
  await threadsStore.getState().ensureThread(ref);

  render(
    <MotionProvider>
      <SessionInspectionActions sessionRef={ref} paneId={paneId} />
      <ActivitySidebar mobile />
    </MotionProvider>,
  );

  expect(screen.queryByRole("button", { name: "Show Overview" })).toBeNull();
  const entry = screen.getByRole("button", { name: "Overview" });
  await user.click(entry);
  const sidebar = await screen.findByTestId("activity-sidebar");
  expect(screen.getAllByRole("dialog", { name: "Overview" })).toEqual([sidebar]);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref, tab: "about" });
  await within(sidebar).findByTestId("session-details-model");
  expect(within(sidebar).getByTestId("session-details-goal").textContent).toContain(goal.objective);
  expect(within(sidebar).getByTestId("session-details-goal-status").textContent).toBe(goal.status);
  await user.keyboard("{Escape}");
  await waitFor(() => expect(document.activeElement).toBe(entry));
});

test("an ordinary session's composer leaves Find and Overview to the header but keeps Conversation display", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  const ref = "ref_composer_header_actions";
  fake.on("thread/read", () => readResponse(ref));
  await threadsStore.getState().ensureThread(ref);
  const restoreSession = registerPaneForTests({
    id: "session",
    title: () => "session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  });
  try {
    const paneId = workspaceStore.getState().openPane("session", { ref });
    render(<SessionChromeView ref={ref} paneId={paneId} placement="composer" />);

    await user.click(screen.getByRole("button", { name: "Session actions" }));
    expect(screen.queryByRole("menuitem", { name: /find/i })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: /Overview/ })).toBeNull();
    await user.click(screen.getByRole("menuitem", { name: "Conversation display…" }));
    expect(screen.getByRole("dialog", { name: "Conversation display" })).toBeTruthy();
  } finally {
    restoreSession();
  }
});

test("a cascade composer keeps Find but leaves Overview to the selected column header", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  const ref = "ref_cascade_owner";
  const originRef = "ref_cascade_origin";
  fake.on("thread/read", () => readResponse(ref));
  await threadsStore.getState().ensureThread(ref);
  // Zoom.tsx hands each cascade column its own sessionZoom pane ID
  // (ConversationSeat.viewFallbackId), and Composer forwards it to
  // SessionChrome. An ordinary session pane showing the same conversation
  // stands beside it: were the explicit owner ignored, the fallback lookup
  // would find that session pane and the header would take Find out of the
  // menu.
  const cascadeParams: SessionZoomParams = {
    ref,
    source: { type: "session", params: { ref: originRef } },
    edges: [{ ownerRef: originRef, childRef: ref, delegateId: "d1" }],
  };
  workspaceStore.setState({
    panes: [
      { id: "pane_ordinary_owner", type: "session", params: { ref }, slot: "main" },
      { id: "pane_cascade_owner", type: "sessionZoom", params: cascadeParams, slot: "secondary" },
    ],
  });

  render(<SessionChromeView ref={ref} paneId="pane_cascade_owner" placement="composer" />);

  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(screen.queryByRole("menuitem", { name: "Overview" })).toBeNull();
  expect(screen.getByRole("menuitem", { name: "Find in session…" })).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Conversation display…" })).toBeTruthy();
});

test("desktop Session actions opens the full Conversation display Dialog, persists selection, and restores trigger focus", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_verbosity"));
  await threadsStore.getState().ensureThread("ref_verbosity");

  render(<SessionChrome ref="ref_verbosity" />);

  const actions = screen.getByRole("button", { name: "Session actions" });
  await user.click(actions);
  await user.click(screen.getByRole("menuitem", { name: "Conversation display…" }));

  const dialog = screen.getByRole("dialog", { name: "Conversation display" });
  expect(dialog.getAttribute("aria-modal")).toBe("true");
  const detailEditor = within(dialog).getByRole("region", { name: "Transcript detail editor" });
  expect(within(detailEditor).getAllByRole("radio")).toHaveLength(6);
  const activity = within(dialog).getByRole("radio", { name: "Activity" });
  await user.click(activity);
  expect(transcriptDisplayStore.getState().local.desktop).toEqual(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
  );
  expect(document.activeElement).toBe(activity);

  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
  expect(document.activeElement).toBe(actions);

  await user.click(actions);
  await user.click(screen.getByRole("menuitem", { name: "Conversation display…" }));
  await user.click(screen.getByRole("button", { name: "Close" }));
  expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
  expect(document.activeElement).toBe(actions);
});

test("desktop Conversation display keeps Edit shared defaults wired to Settings Transcript", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_verbosity_settings"));
  await threadsStore.getState().ensureThread("ref_verbosity_settings");
  window.history.replaceState({}, "", "/");

  render(<SessionChrome ref="ref_verbosity_settings" />);
  await user.click(screen.getByRole("button", { name: "Session actions" }));
  await user.click(screen.getByRole("menuitem", { name: "Conversation display…" }));
  await user.click(screen.getByRole("button", { name: "Edit shared defaults" }));

  expect(window.location.pathname).toBe("/settings/transcript");
});

test("mobile Session actions opens the full Conversation display bottom Sheet", async () => {
  const restoreViewport = installMobileViewport();
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_verbosity_mobile"));
  await threadsStore.getState().ensureThread("ref_verbosity_mobile");

  try {
    render(<SessionChrome ref="ref_verbosity_mobile" />);
    const actions = screen.getByRole("button", { name: "Session actions" });
    await user.click(actions);
    await user.click(screen.getByRole("menuitem", { name: "Conversation display…" }));

    const sheet = screen.getByRole("dialog", { name: "Conversation display" });
    expect(sheet.className).toContain("bottom");
    const detailEditor = within(sheet).getByRole("region", { name: "Transcript detail editor" });
    const picker = within(detailEditor).getByRole("combobox", { name: "Transcript detail" });
    expect(within(picker).getAllByRole("option")).toHaveLength(6);
    await user.selectOptions(picker, "activity");
    expect(picker).toHaveProperty("value", "activity");
    expect(detailEditor.querySelector("summary")).not.toBeNull();

    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
    expect(document.activeElement).toBe(actions);
  } finally {
    restoreViewport();
  }
});

test("mobile Overview focuses and scopes a background session", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  const fake = connectFakeClient();
  const backgroundRef = "ref_background_activity";
  const focusedRef = "ref_focused_activity";
  fake.on("thread/read", ({ ref }) => readResponse(ref ?? backgroundRef));
  await threadsStore.getState().ensureThread(backgroundRef);
  await threadsStore.getState().ensureThread(focusedRef);
  workspaceStore.setState({
    panes: [
      { id: "pane_background_activity", type: "session", params: { ref: backgroundRef }, slot: "main" },
      { id: "pane_focused_activity", type: "session", params: { ref: focusedRef }, slot: "secondary" },
    ],
    focusedPaneId: "pane_focused_activity",
  });

  render(
    <>
      <SessionChromeView ref={backgroundRef} />
      <SessionChromeView ref={focusedRef} />
    </>,
  );
  const actions = screen.getAllByRole("button", { name: "Session actions" });
  const backgroundActions = actions[0];
  if (!backgroundActions) throw new Error("background SessionChrome action is missing");
  await user.click(backgroundActions);
  await user.click(screen.getByRole("menuitem", { name: "Overview" }));

  expect(workspaceStore.getState().focusedPaneId).toBe(
    workspaceStore.getState().panes.find((pane) => (pane.params as { ref?: string }).ref === backgroundRef)?.id,
  );
  expect(activitySidebarStore.getState().ref).toBe(backgroundRef);
  expect(activitySidebarStore.getState().open).toBe(true);
});

test("mobile Overview menu marks the sidebar open for its session", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  const fake = connectFakeClient();
  const ref = "ref_mobile_activity_check";
  fake.on("thread/read", () => readResponse(ref));
  await threadsStore.getState().ensureThread(ref);
  workspaceStore.setState({
    panes: [{ id: "pane_mobile_activity_check", type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: "pane_mobile_activity_check",
  });
  activitySidebarStore.getState().openWith();

  render(<SessionChromeView ref={ref} />);
  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(screen.getByRole("menuitem", { name: "Overview ✓" })).toBeTruthy();
});

test("Tasks is absent from the desktop session menu", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");

  render(<SessionChrome ref="ref_a" />);
  await settleActivityDiscovery("ref_a");
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: /Tasks/ })).toBeNull();
});

test("menu offers Pin/Archive/Delete when the session is in the tree; omits them otherwise", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_a", { status: { type: "ended" } }));
  await threadsStore.getState().ensureThread("ref_a");
  setLocation("ref_a");

  render(<SessionChrome ref="ref_a" />);
  await settleActivityDiscovery("ref_a");
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.getByRole("menuitem", { name: "Pin this session…" })).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Archive" })).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Delete…" })).toBeTruthy();
  await user.keyboard("{Escape}");

  // A missing location keeps organization actions absent.
  act(() => resetNavigationStoreForTests());
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: "Pin this session…" })).toBeNull();
  expect(screen.queryByRole("menuitem", { name: "Archive" })).toBeNull();
  expect(screen.queryByRole("menuitem", { name: "Delete…" })).toBeNull();
});

test("session-menu archive addresses the canonical ref so a remote row's decision sticks", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("host-a:r1"));
  await threadsStore.getState().ensureThread("host-a:r1");
  setLocation("host-a:r1");
  navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });
  fake.on("evener/archive/set", (params) => {
    // The bare session ID ("sess_host-a:r1") would be stored as this hub's own
    // decision, which the remote row never reads back.
    expect(params).toEqual({ kind: "session", id: "host-a:r1", archived: true });
    return { ok: true, navigation: { generation_id: "generation_test", targets: [] } };
  });

  render(<SessionChrome ref="host-a:r1" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Archive" }));

  expect(fake.calls).toContainEqual({
    method: "evener/archive/set",
    params: { kind: "session", id: "host-a:r1", archived: true },
  });
});

test.each(["failed", "broadcast-first", "deferred", "archived project"])(
  "session unarchive confirms placement: %s",
  async (scenario) => {
    const user = userEvent.setup();
    const fake = connectFakeClient();
    const ref = "local:ref_left_archive";
    const gate = deferred<void>();
    const target = { kind: "section" as const, section: "live" as const, revision: 2 };
    const invalidate = (sequence: number) =>
      fake.emitNotification(
        navigationInvalidatedNotification({
          generationId: "generation_test",
          sequence,
          targets: [target],
        }),
      );
    let saved = false;
    let recovered = false;
    fake.on("thread/read", () => readResponse(ref));
    await threadsStore.getState().ensureThread(ref);
    fake.on("evener/navigation/read", async (params) => {
      if (params.resource === "manifest") return wireSnapshot(params, manifest());
      if (params.resource !== "location") throw new Error(params.resource);
      if (saved) await gate.promise;
      if (saved && scenario === "failed" && !recovered) throw new Error("transport unavailable");
      const archivedTier = !saved || (scenario === "deferred" && !recovered);
      const archived = archivedTier || scenario === "archived project";
      const data = locationWithSession(ref);
      const result = wireSnapshot(
        params,
        { session: { ...data.session, archived } },
        `"${archivedTier}"`,
        archivedTier ? 1 : 2,
      );
      Object.assign((result.data as { metadata: object }).metadata, { tier: archivedTier ? "archived" : "recent" });
      return result;
    });
    navigationStore.init(fake, capability());
    const release = navigationStore.getState().retainLocation(ref);
    await navigationStore.getState().lookupLocation(ref, "retained");
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    installSettledArchiveReader();
    resetToastStoreForTests();
    fake.on("evener/archive/set", () => {
      saved = true;
      if (scenario === "broadcast-first") invalidate(1);
      const targets = scenario === "broadcast-first" || scenario === "deferred" ? [] : [target];
      return { ok: true, navigation: { generation_id: "generation_test", targets, deferred: scenario === "deferred" } };
    });
    render(<SessionChrome ref={ref} />);
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    await user.click(screen.getByRole("menuitem", { name: "Unarchive" }));
    const location = () => navigationStore.getState().resources.get(keyID({ kind: "location", ref }));
    expect(location()?.loading).toBe(true);
    expect.soft(port.calls).toEqual([]);
    await act(async () => gate.resolve());
    expect(location()?.loading).toBe(false);
    if (scenario === "failed" || scenario === "deferred") {
      if (scenario === "failed") expect(location()?.error).toBeInstanceOf(Error);
      expect.soft(toastKinds()).toEqual(["info"]);
      expect.soft(port.calls).toEqual([]);
      recovered = true;
      await act(async () => invalidate(1));
      expect(location()?.error).toBeNull();
      expect(selectSessionArchived(ref, navigationStore.getState())).toBe(false);
    } else {
      expect(toastKinds()).toEqual([]);
      expect(port.calls).toEqual([{ refs: [ref, ref.slice(6)], archived: scenario === "archived project" }]);
    }
    expect(fake.calls.filter((call) => call.method === "evener/archive/set")).toHaveLength(1);
    act(release);
  },
);

test.each(["reconnected", "generation advanced", "client replaced"])(
  "session archive respects navigation ownership: %s",
  async (scenario) => {
    const fake = connectFakeClient();
    const ref = "local:archive_owner";
    const initialize = await fake.connect();
    const port = new ArchiveRecordingPort();
    setTranscriptCachePortForTests(port);
    installSettledArchiveReader();
    let generation = "g1";
    const reconnect = () => {
      fake.emitStateChange("reconnecting");
      generation = "g2";
      fake.emitReady({ ...initialize, navigation: capability(generation) });
    };
    fake.on("evener/navigation/read", (params) => {
      const data =
        params.resource === "manifest"
          ? manifest()
          : { session: { ...locationWithSession(ref).session, archived: true } };
      return wireSnapshot(params, data, `"${generation}"`, 1, generation);
    });
    navigationStore.init(fake, capability(generation));
    if (scenario === "reconnected") reconnect();
    fake.on("evener/archive/set", () => {
      const receipt = generation;
      if (scenario === "generation advanced") reconnect();
      if (scenario === "client replaced") connectFakeClient();
      return { ok: true, navigation: { generation_id: receipt, targets: [] } };
    });
    const notices: string[] = [];
    await setSessionArchived(ref, true, (kind) => notices.push(kind));
    expect(navigationStore.getState().clientGenerationID).toBe(generation);
    expect(notices).toEqual([]);
    expect(port.calls).toEqual(scenario === "reconnected" ? [{ refs: [ref, ref.slice(6)], archived: true }] : []);
    expect(fake.calls.filter((call) => call.method === "evener/archive/set")).toHaveLength(1);
  },
);

test("session-menu pin assignment uses typed AppWire and converges its navigation receipt", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_pin"));
  fake.on("evener/session-pin/assign", (params) => {
    expect(params).toEqual({ sessionRef: "ref_pin", sectionId: "research" });
    return {
      ok: true,
      changed: true,
      assignment: {
        sessionRef: "local:sess_ref_pin",
        section: { id: "research", name: "Research", memberCount: 1 },
      },
      navigation: {
        generation_id: "generation_test",
        targets: [{ kind: "pin_section", section_id: "research", revision: 2 }],
      },
    };
  });
  await threadsStore.getState().ensureThread("ref_pin");
  setLocation("ref_pin");
  connectionStore.setState({ client: new FakeClient("ready") });
  const pinKey = { kind: "pin_catalog", offset: 0, limit: 100 } as const;
  const pinCatalog = {
    key: pinKey,
    data: {
      generation_id: "generation_test",
      revision: 1,
      pin_sections: [{ id: "research", name: "Research", count: 0 }],
      remaining: 0,
    },
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: "etag-pins",
    loading: false,
    stale: false,
    error: null,
    generationID: "generation_test",
  };
  const convergenceOrder: string[] = [];
  const trackPinSection = vi.fn((sectionID: string) => convergenceOrder.push(`track:${sectionID}`));
  const applyNavigationMutation = vi.fn(async () => {
    convergenceOrder.push("apply");
  });
  navigationStore.setState((state) => {
    const resources = new Map(state.resources);
    resources.set(keyID(pinKey), pinCatalog);
    return {
      resources,
      loadPinCatalogPages: vi.fn().mockResolvedValue(undefined),
      trackPinSection,
      applyNavigationMutation,
    };
  });

  render(<SessionChrome ref="ref_pin" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Pin this session…" }));
  await user.click(await screen.findByRole("button", { name: "Research" }));

  await waitFor(() =>
    expect(fake.calls).toContainEqual({
      method: "evener/session-pin/assign",
      params: { sessionRef: "ref_pin", sectionId: "research" },
    }),
  );
  expect(applyNavigationMutation).toHaveBeenCalledWith({
    generation_id: "generation_test",
    targets: [{ kind: "pin_section", section_id: "research", revision: 2 }],
  });
  expect(convergenceOrder).toEqual(["track:research", "apply"]);
});

test("menu Shut down is gated on capabilities.shutdown", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: { ref: "ref_a", capabilities: { ...CAPABILITIES, shutdown: false }, queue: { revision: 0 } },
    }),
  );
  await threadsStore.getState().ensureThread("ref_a");

  render(<SessionChrome ref="ref_a" />);
  await settleActivityDiscovery("ref_a");
  await user.click(screen.getByRole("button", { name: /session actions/i }));

  expect(screen.getByRole("menuitem", { name: "Shut down" }).getAttribute("aria-disabled")).toBe("true");
});

test("Overview About reads the work time of the SAME ref passed to SessionChrome", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () =>
    readResponse("ref_d", {
      evener: { ref: "ref_d", capabilities: CAPABILITIES, queue: { revision: 0 }, workMillis: 125_000 },
    }),
  );
  await threadsStore.getState().ensureThread("ref_d");

  workspaceStore.setState({
    panes: [{ id: "session-d", type: "session", params: { ref: "ref_d" }, slot: "main" }],
    focusedPaneId: "session-d",
  });
  render(
    <MotionProvider>
      <SessionChrome ref="ref_d" />
      <ActivitySidebar mobile />
    </MotionProvider>,
  );
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Overview" }));
  await user.click(await screen.findByRole("tab", { name: "About" }));

  expect((await screen.findByTestId("session-details-work-time")).textContent).toContain("2m");
});

test("every composed piece acts on the SAME ref passed to SessionChrome", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_b", { name: "Session B" }));
  await threadsStore.getState().ensureThread("ref_b");
  let renamedTo: unknown;
  fake.on("evener/thread/name/set", (params) => {
    renamedTo = params;
    return {};
  });

  render(<SessionChrome ref="ref_b" />);

  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Rename" }));
  const dialog = await screen.findByRole("dialog");
  const input = dialog.querySelector("input");
  if (!input) throw new Error("rename dialog missing its input");
  await user.clear(input);
  await user.type(input, "New name");
  await user.click(screen.getByRole("button", { name: "Rename" }));

  await waitFor(() => expect(renamedTo).toEqual({ ref: "ref_b", name: "New name" }));
});

test("the session menu does not expose the tasks panel", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_c"));
  await threadsStore.getState().ensureThread("ref_c");
  render(<SessionChrome ref="ref_c" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: "Tasks" })).toBeNull();
});

const desktopOverviewPaneStates: { name: string; panes: OpenPaneRecord[] }[] = [
  {
    name: "with a saved Details pane",
    panes: [
      { id: "session-inline", type: "session", params: { ref: "ref_inline" }, slot: "main" },
      { id: "saved-details", type: "sessionDetails", params: { ref: "ref_inline" }, slot: "secondary" },
    ],
  },
  {
    name: "without a saved Details pane",
    panes: [{ id: "session-inline", type: "session", params: { ref: "ref_inline" }, slot: "main" }],
  },
];

test.each(desktopOverviewPaneStates)(
  "desktop Overview toggles the sidebar without changing workspace panes: $name",
  async ({ panes: initialPanes }) => {
    const user = userEvent.setup();
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_inline"));
    fake.on("evener/jobs/list", () => ({ data: emptyActivityTree() }));
    await threadsStore.getState().ensureThread("ref_inline");
    workspaceStore.setState({ panes: initialPanes, focusedPaneId: "session-inline" });
    const panes = workspaceStore.getState().panes;

    render(<SessionChrome ref="ref_inline" />);
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    await user.click(screen.getByRole("menuitem", { name: "Overview" }));
    expect(activitySidebarStore.getState().open).toBe(true);
    expect(workspaceStore.getState().panes).toEqual(panes);

    // The checked adornment is a live toggle, not a label: selecting a checked
    // item must CLOSE the sidebar.
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    await user.click(screen.getByRole("menuitem", { name: "Overview ✓" }));
    expect(activitySidebarStore.getState().open).toBe(false);
    expect(workspaceStore.getState().panes).toEqual(panes);
  },
);

test("the menu marks Overview checked without exposing a pre-opened Details pane", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_checked"));
  fake.on("evener/jobs/list", () => ({ data: emptyActivityTree() }));
  await threadsStore.getState().ensureThread("ref_checked");
  workspaceStore.getState().openPane("sessionDetails", { ref: "ref_checked" });
  // Activity's check is the sidebar's open state, scoped to this session.
  activitySidebarStore.getState().openWith();
  const restoreSession = registerPaneForTests({
    id: "session",
    title: () => "session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  });
  try {
    workspaceStore.getState().openPane("session", { ref: "ref_checked" });

    render(<SessionChrome ref="ref_checked" />);
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    expect(screen.queryByRole("menuitem", { name: /Details/ })).toBeNull();
    expect(screen.getByRole("menuitem", { name: "Overview ✓" })).toBeTruthy();
  } finally {
    restoreSession();
  }
});

test("desktop Overview toggles closed only when the sidebar is scoped to this session", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_b"));
  fake.on("evener/jobs/list", () => ({ data: emptyActivityTree() }));
  await threadsStore.getState().ensureThread("ref_b");
  const restoreSession = registerPaneForTests({
    id: "session",
    title: () => "session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  });
  try {
    // Sidebar open on session A.
    workspaceStore.getState().openPane("session", { ref: "local:a" });
    activitySidebarStore.getState().openWith();
    expect(activitySidebarStore.getState().open).toBe(true);

    // A fresh conversation does not inherit the open state of another root.
    act(() => {
      workspaceStore.getState().openPane("session", { ref: "ref_b" });
    });
    render(<SessionChrome ref="ref_b" />);
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    await user.click(screen.getByRole("menuitem", { name: "Overview" }));
    expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: "ref_b" });
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    await user.click(screen.getByRole("menuitem", { name: "Overview ✓" }));
    expect(activitySidebarStore.getState().open).toBe(false);
  } finally {
    restoreSession();
  }
});

test("mobile chrome opens Overview without changing workspace panes", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_mobile"));
  await threadsStore.getState().ensureThread("ref_mobile");

  workspaceStore.setState({
    panes: [{ id: "session-mobile", type: "session", params: { ref: "ref_mobile" }, slot: "main" }],
    focusedPaneId: "session-mobile",
  });
  const panes = workspaceStore.getState().panes;
  render(
    <MotionProvider>
      <SessionChrome ref="ref_mobile" />
      <ActivitySidebar mobile />
    </MotionProvider>,
  );
  expect(workspaceStore.getState().panes).toEqual(panes);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Overview" }));
  expect(activitySidebarStore.getState().open).toBe(true);
  const sidebar = await screen.findByTestId("activity-sidebar");
  await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
  await waitFor(() => expect(sidebar.contains(document.activeElement)).toBe(true));
  await user.click(screen.getByRole("tab", { name: "About" }));
  await user.keyboard("{Escape}");
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("button", { name: "Session actions" })));
  expect(workspaceStore.getState().panes).toEqual(panes);
});

test("session action markers name their owning ref and pane instead of the focused session", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", ({ ref }) => readResponse(ref ?? "ref_owner"));
  await threadsStore.getState().ensureThread("ref_owner");
  workspaceStore.setState({
    panes: [
      { id: "owner-pane", type: "session", params: { ref: "ref_owner" }, slot: "main" },
      { id: "other-pane", type: "session", params: { ref: "ref_other" }, slot: "secondary" },
    ],
    focusedPaneId: "other-pane",
  });
  render(<SessionChrome ref="ref_owner" />);
  await settleActivityDiscovery("ref_owner");
  const trigger = screen.getByRole("button", { name: "Session actions" });
  const marker = trigger.querySelector<HTMLElement>("[data-session-actions-ref]");
  expect(marker?.dataset.sessionActionsRef).toBe("ref_owner");
  expect(marker?.dataset.paneId).toBe("owner-pane");
});

test.each(["removed", "hidden ancestor"])(
  "phone Overview returns to a visible session action when its original trigger is %s",
  async (condition) => {
    installMobileViewport();
    const user = userEvent.setup();
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_return"));
    await threadsStore.getState().ensureThread("ref_return");
    workspaceStore.setState({
      panes: [{ id: "return-pane", type: "session", params: { ref: "ref_return" }, slot: "main" }],
      focusedPaneId: "return-pane",
    });
    const original = render(<SessionChrome ref="ref_return" />);
    const replacement = render(<SessionChrome ref="ref_return" placement="menu" />);
    render(
      <MotionProvider>
        <ActivitySidebar mobile />
      </MotionProvider>,
    );
    await user.click(within(original.container).getByRole("button", { name: "Session actions" }));
    await user.click(screen.getByRole("menuitem", { name: "Overview" }));
    const sidebar = await screen.findByTestId("activity-sidebar");
    await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
    await waitFor(() => expect(sidebar.contains(document.activeElement)).toBe(true));
    if (condition === "removed") original.unmount();
    else original.container.style.display = "none";
    await user.click(screen.getByRole("tab", { name: "About" }));
    await user.keyboard("{Escape}");
    const trigger = within(replacement.container).getByRole("button", { name: "Session actions" });
    await waitFor(() => expect(document.activeElement).toBe(trigger));
    expect(trigger.querySelector<HTMLElement>("[data-session-actions-ref]")?.dataset.paneId).toBe("return-pane");
  },
);

// Mobile cadence relocation (2026-07-30-mobile-session-layout-design.md,
// decision 3): the session header's liveness cadence moves into the footer
// chrome row, because the pane header itself is hidden on mobile. Rendered
// always, shown only below the breakpoint via CSS - panes never ask "am I
// mobile?".
test("composes the session liveness cadence into the chrome row", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_cad", { status: { type: "active" } }));
  await threadsStore.getState().ensureThread("ref_cad");

  render(<SessionChrome ref="ref_cad" />);
  await settleActivityDiscovery("ref_cad");

  const slot = document.querySelector('[data-testid="session-chrome-cadence"]');
  expect(slot).not.toBeNull();
  // The Cadence widget itself renders inside the slot.
  expect(slot!.querySelector('[data-testid="cadence-dot"]')).not.toBeNull();
});

// The "..." menu must never overflow onto a line of its own. It used to:
// with StatusRow, the goal chip and .right as flat items of a
// flex-wrap:wrap .chrome, .right was the item the wrap pushed down whole
// whenever the status facts plus the triggers exceeded the chrome width -
// a full extra footer row holding only the "...", and a reflow every time
// the content crossed the threshold. The fix is structural: .chrome never
// wraps and has exactly two children - .body (which owns compression)
// and .right (flex:none, so the menu always shares the one top-level
// line). These two tests lock both halves of that.
test("the chrome row is exactly [.body, .right], with the status content inside .body", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_structure"));
  await threadsStore.getState().ensureThread("ref_structure");

  render(<SessionChrome ref="ref_structure" />);

  const chrome = await screen.findByTestId("session-chrome");
  const body = screen.getByTestId("session-chrome-body");
  // Exactly two direct children: the compressing body, then the right group.
  expect(chrome.children).toHaveLength(2);
  expect(chrome.children[0]).toBe(body);
  const right = chrome.children[1] as Element;
  // The menu lives in .right, the compressible content in .body.
  expect(right.querySelector('[data-testid="session-chrome-body"]')).toBeNull();
  expect(right.contains(screen.getByRole("button", { name: /session actions/i }))).toBe(true);
  expect(body.contains(screen.getByTestId("status-row"))).toBe(true);
  expect(body.contains(screen.getByTestId("session-chrome-cadence"))).toBe(true);
});

test("session menu ignores delegate pushes and equal summary reads but follows live counts and status", async () => {
  const fake = connectFakeClient();
  const ref = "local:owner";
  let active = 1;
  let jobs = 0;
  // The menu counts subagents at every depth: the subtree read, which the
  // subagent count owns apart from the session's discovery read.
  fake.on("evener/thread/activity/read", ({ scope }) => ({
    ...activitySummary(ref, scope),
    // The session's own delegate count never moves; only the subtree's
    // does, so the label can only follow the subtree count.
    delegates:
      scope === "subtree"
        ? { known: true, total: active, active, completed: 0, failed: 0 }
        : { known: true, total: 9, active: 9, completed: 0, failed: 0 },
    jobs: { known: true, total: jobs, active: jobs, completed: 0, failed: 0 },
  }));
  const reads = (subtree: boolean) =>
    fake.calls.filter(
      (c) =>
        c.method === "evener/thread/activity/read" &&
        ((c.params as { scope?: string }).scope === "subtree") === subtree,
    );
  const sessionReads = () => reads(false);
  const subtreeReads = () => reads(true);
  await threadsStore.getState().ensureThread(ref);
  let commits = 0;
  render(
    <Profiler
      id="menu"
      onRender={() => {
        commits++;
      }}
    >
      <SessionChrome ref={ref} placement="menu" />
    </Profiler>,
  );
  await settleActivityDiscovery(ref);
  expect(sessionReads()).toHaveLength(1);
  // The menu's subagent count is one shared read.
  await waitFor(() => expect(sessionActivitySnapshot(fake, ref, "subtree")?.summary?.delegates.active).toBe(1));
  expect(subtreeReads()).toHaveLength(1);
  commits = 0;
  const update = subagentResumedFinishedNotification();
  if (update.method !== "evener/delegate/updated") throw new Error("Expected a delegate update");
  const target = { ref, threadId: "owner" };
  const { delegate } = update.params;
  act(() => fake.emitNotification({ ...update, params: { ...target, delegate } }));
  expect(threadsStore.getState().threads.get(ref)?.delegates?.[0]?.delegateId).toBe(delegate.delegateId);
  expect.soft(commits).toBe(0);
  const refresh = () =>
    act(async () => {
      fake.emitNotification(activityChangedNotification(target, ["summary"]));
      await settleSessionActivityForTests(fake, ref, "session", "summary");
      await settleSessionActivityForTests(fake, ref, "subtree", "summary");
    });
  commits = 0;
  await refresh();
  expect(sessionReads()).toHaveLength(2);
  expect(subtreeReads()).toHaveLength(2);
  expect.soft(commits).toBe(0);
  const user = userEvent.setup();
  await user.click(within(screen.getByTestId("session-chrome-menu")).getByRole("button"));
  const counts = () => screen.getByRole("menu").textContent?.match(/\d+/g);
  expect(counts()).toEqual(["1"]);
  active = 3;
  await refresh();
  expect(counts()).toEqual(["3"]);
  jobs = 2;
  await refresh();
  expect(counts()).toEqual(["5"]);
  const liveActions = screen.getAllByRole("menuitem").length;
  act(() =>
    fake.emitNotification({ method: "thread/status/changed", params: { ...target, status: { type: "closed" } } }),
  );
  expect(screen.getAllByRole("menuitem")).toHaveLength(liveActions - 1);
  expect(
    fake.calls.filter((c) => c.method === "evener/thread/jobs/list" || c.method === "evener/thread/delegates/list"),
  ).toHaveLength(0);
});

// --- Action errors, navigation convergence, force-stop & delete gates ------

async function openActionMenu(user: ReturnType<typeof userEvent.setup>, menuItem: string | RegExp) {
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: menuItem }));
}

async function confirmDialogButton(user: ReturnType<typeof userEvent.setup>, name: string | RegExp) {
  const dialog = await screen.findByRole("dialog");
  await user.click(within(dialog).getByRole("button", { name }));
  return dialog;
}

test("rename failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_rename", { name: "Old Name" }));
  fake.on("evener/thread/name/set", () => {
    throw new Error("name already taken");
  });
  await threadsStore.getState().ensureThread("ref_rename");

  renderWithToast(<SessionChrome ref="ref_rename" />);
  await openActionMenu(user, "Rename");
  const dialog = await screen.findByRole("dialog");
  const input = dialog.querySelector("input");
  if (!input) throw new Error("rename dialog missing its input");
  await user.clear(input);
  await user.type(input, "New Name");
  await user.click(screen.getByRole("button", { name: "Rename" }));

  expect(await screen.findByText("Couldn't rename session: name already taken")).toBeTruthy();
  const openDialog = screen.getByRole("dialog", { name: "Rename session" });
  expect(within(openDialog).getByRole("button", { name: "Rename" }).hasAttribute("disabled")).toBe(false);
});

test("shutdown failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_shutdown"));
  fake.on("thread/shutdown", () => {
    throw new Error("shutdown failed");
  });
  await threadsStore.getState().ensureThread("ref_shutdown");

  renderWithToast(<SessionChrome ref="ref_shutdown" />);
  await openActionMenu(user, "Shut down");
  await confirmDialogButton(user, /shut down/i);

  expect(await screen.findByText("Couldn't shut down session: shutdown failed")).toBeTruthy();
  expect(screen.getByRole("dialog", { name: "Shut down this session?" })).toBeTruthy();
});

test("v1 navigation mode still renames through AppWire", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_v1rename", { name: "Old" }));
  fake.on("evener/thread/name/set", () => ({}));
  await threadsStore.getState().ensureThread("ref_v1rename");
  setLocation("ref_v1rename");

  renderWithToast(<SessionChrome ref="ref_v1rename" />);
  await openActionMenu(user, "Rename");
  const dialog = await screen.findByRole("dialog");
  const input = dialog.querySelector("input");
  if (!input) throw new Error("rename dialog missing its input");
  await user.clear(input);
  await user.type(input, "New Name");
  await user.click(screen.getByRole("button", { name: "Rename" }));

  await waitFor(() => {
    expect(fake.calls).toContainEqual({
      method: "evener/thread/name/set",
      params: { ref: "ref_v1rename", name: "New Name" },
    });
  });
});

test("v2 shutdown installs an invalidation waiter and converges after the RPC", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_v1sd"));
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread("ref_v1sd");
  setLocation("ref_v1sd");

  let waiterPredicate: ((payload: { targets: unknown[]; generationId: string }) => boolean) | undefined;
  let resolveWaiter!: () => void;
  const awaitNavigationInvalidation = vi.fn(
    (predicate?: (payload: { targets: unknown[]; generationId: string }) => boolean) => {
      waiterPredicate = predicate;
      return {
        promise: new Promise<{ targets: unknown[]; generationId: string }>((resolve) => {
          resolveWaiter = () =>
            resolve({ targets: [{ kind: "section", section: "live" }], generationId: "generation_test" });
        }),
        cancel: vi.fn(),
      };
    },
  );
  const awaitNavigationTargets = vi.fn(() => Promise.resolve());
  const applyNavigationMutation = vi.fn<ReturnType<typeof navigationStore.getState>["applyNavigationMutation"]>(() =>
    Promise.resolve(),
  );
  vi.spyOn(navigationModule, "awaitNavigationConvergence").mockImplementation(async (waiter) => {
    const payload = await waiter.promise;
    await applyNavigationMutation({ generation_id: payload.generationId, targets: payload.targets });
  });
  navigationStore.setState({
    mode: "v3",
    awaitNavigationInvalidation: awaitNavigationInvalidation as never,
    awaitNavigationTargets: awaitNavigationTargets as never,
    applyNavigationMutation: applyNavigationMutation as never,
  });

  renderWithToast(<SessionChrome ref="ref_v1sd" />);
  await openActionMenu(user, "Shut down");
  await confirmDialogButton(user, /shut down/i);

  await waitFor(() => expect(awaitNavigationInvalidation).toHaveBeenCalledTimes(1));
  expect(waiterPredicate).toBeDefined();
  expect(
    waiterPredicate!({ targets: [{ kind: "pin_section", sectionId: "other" }], generationId: "generation_test" }),
  ).toBe(false);
  resolveWaiter();
  await waitFor(() => expect(applyNavigationMutation).toHaveBeenCalledTimes(1));
  expect(applyNavigationMutation).toHaveBeenCalledWith({
    generation_id: "generation_test",
    targets: [{ kind: "section", section: "live" }],
  });
});

test("v2 shutdown cancels the invalidation waiter on RPC failure", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_v1sdf"));
  fake.on("thread/shutdown", () => {
    throw new Error("v1 shutdown failed");
  });
  await threadsStore.getState().ensureThread("ref_v1sdf");
  setLocation("ref_v1sdf");

  const cancel = vi.fn();
  const awaitNavigationInvalidation = vi.fn(() => ({
    promise: new Promise<never>(() => undefined),
    cancel,
  }));
  const awaitNavigationTargets = vi.fn(() => Promise.resolve());
  const applyNavigationMutation = vi.fn(() => Promise.resolve());
  navigationStore.setState({
    mode: "v3",
    awaitNavigationInvalidation: awaitNavigationInvalidation as never,
    awaitNavigationTargets: awaitNavigationTargets as never,
    applyNavigationMutation: applyNavigationMutation as never,
  });

  renderWithToast(<SessionChrome ref="ref_v1sdf" />);
  await openActionMenu(user, "Shut down");
  await confirmDialogButton(user, /shut down/i);

  expect(await screen.findByText("Couldn't shut down session: v1 shutdown failed")).toBeTruthy();
  await waitFor(() => expect(cancel).toHaveBeenCalledTimes(1));
  expect(awaitNavigationTargets).not.toHaveBeenCalled();
  expect(applyNavigationMutation).not.toHaveBeenCalled();
});

test("archive toggle failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_archive"));
  fake.on("evener/archive/set", (params) => {
    expect(params).toEqual({ kind: "session", id: "ref_archive", archived: true });
    throw new Error("archive failed");
  });
  await threadsStore.getState().ensureThread("ref_archive");
  setLocation("ref_archive");

  renderWithToast(<SessionChrome ref="ref_archive" />);
  await openActionMenu(user, "Archive");

  expect(await screen.findByText("Couldn't update archive state: archive failed")).toBeTruthy();
});

test.each(["resolve", "reject"])(
  "chrome fences deletion before held navigation can %s",
  { timeout: 3_000 },
  async (outcome) => {
    const user = userEvent.setup();
    const fake = connectFakeClient();
    const ref = "local:chrome-delete";
    fake.on("thread/read", () => readResponse(ref, { name: "Delete target", status: { type: "ended" } }));
    await threadsStore.getState().ensureThread(ref);
    setLocation(ref);
    let finish: (() => void) | undefined;
    const convergence = new Promise<void>((resolve, reject) => {
      finish = () => (outcome === "reject" ? reject(new Error("navigation unavailable")) : resolve());
    });
    const applyNavigationMutation = vi.fn(() => convergence);
    navigationStore.setState({ applyNavigationMutation });
    const postMessage = vi.fn();
    setCacheChannelFactoryForTests(
      () => Object.assign(new EventTarget(), { postMessage, close() {} }) as unknown as BroadcastChannel,
    );
    fake.on("evener/session/delete", () => ({
      deleted: ["chrome-delete", ref],
      skipped: [],
      navigation: { generation_id: "generation_test", targets: [] },
    }));
    renderWithToast(<SessionChrome ref={ref} />);
    try {
      await openActionMenu(user, /Delete/);
      await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
      expect(applyNavigationMutation).toHaveBeenCalledTimes(1);
      expect(threadsStore.getState().deletedRefs.has(ref)).toBe(true);
      expect(postMessage).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ kind: "deletion", refs: [ref] }));
      await act(async () => {
        finish?.();
      });
      expect(postMessage).toHaveBeenCalledTimes(1);
      if (outcome === "reject")
        expect(screen.getByText('Couldn\'t delete "Delete target": navigation unavailable')).toBeTruthy();
    } finally {
      await act(async () => {
        finish?.();
      });
    }
  },
);

test("delete failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_del", { name: "Del Session", status: { type: "ended" } }));
  fake.on("evener/session/delete", (params) => {
    expect(params).toEqual({ ref: "ref_del" });
    throw new Error("delete failed");
  });
  await threadsStore.getState().ensureThread("ref_del");
  setLocation("ref_del");

  renderWithToast(<SessionChrome ref="ref_del" />);
  await openActionMenu(user, /Delete/);
  await confirmDialogButton(user, /delete/i);

  expect(await screen.findByText('Couldn\'t delete "Del Session": delete failed')).toBeTruthy();
  expect(screen.getByRole("dialog", { name: "Delete session?" })).toBeTruthy();
});

test("delete with skipped sessions shows a warning toast", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_skip", { name: "Skip Session", status: { type: "ended" } }));
  fake.on("evener/session/delete", (params) => {
    expect(params).toEqual({ ref: "ref_skip" });
    return {
      deleted: ["other_ref"],
      skipped: [{ id: "ref_skip", reason: "still in use" }],
      navigation: { generation_id: "generation_test", targets: [] },
    };
  });
  await threadsStore.getState().ensureThread("ref_skip");
  setLocation("ref_skip");
  navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });

  renderWithToast(<SessionChrome ref="ref_skip" />);
  await openActionMenu(user, /Delete/);
  await confirmDialogButton(user, /delete/i);

  expect(await screen.findByText('Couldn\'t delete "Skip Session": still in use')).toBeTruthy();
});

test("a delete that showed the tree confirmation sends includeChildren", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_tree", { name: "Tree", status: { type: "ended" } }));
  const params = vi.fn();
  fake.on("evener/session/delete", (sent) => {
    params(sent);
    return {
      deleted: ["ref_tree"],
      skipped: [],
      navigation: { generation_id: "generation_test", targets: [] },
    };
  });
  await threadsStore.getState().ensureThread("ref_tree");
  setLocation("ref_tree", { deletes_children: true });
  navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });

  renderWithToast(<SessionChrome ref="ref_tree" />);
  await openActionMenu(user, /Delete/);
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));

  await waitFor(() => expect(params).toHaveBeenCalledWith({ ref: "ref_tree", includeChildren: true }));
});

test.each(["success", "failure"])("force stop requires confirmation and waits for exit: %s", async (outcome) => {
  const user = userEvent.setup();
  const ref = "local:force-stop";
  const fake = connectFakeClient();
  setLocation(ref);
  let stopped = false;
  fake.on("thread/read", () =>
    readResponse(ref, {
      status: { type: stopped ? "notLoaded" : "restartRequired" },
      evener: { ref, capabilities: { ...CAPABILITIES, shutdown: false }, queue: { revision: 0 } },
    }),
  );
  let finish: (() => void) | undefined;
  fake.on(
    "evener/thread/forceStop",
    () =>
      new Promise((resolve, reject) => {
        finish = () => {
          if (outcome === "failure") reject(new Error("exit not confirmed"));
          else {
            stopped = true;
            resolve({});
          }
        };
      }),
  );
  await threadsStore.getState().ensureThread(ref);
  renderWithToast(<SessionChrome ref={ref} />);
  await openActionMenu(user, "Force shutdown…");
  expect(fake.calls.filter((call) => call.method === "evener/thread/forceStop")).toHaveLength(0);
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel" }));
  expect(fake.calls.filter((call) => call.method === "evener/thread/forceStop")).toHaveLength(0);
  await openActionMenu(user, "Force shutdown…");
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }));
  await flushPendingTurnsProjectionForTests();
  expect(fake.calls.filter((call) => call.method === "evener/thread/forceStop")).toEqual([
    expect.objectContaining({ params: { ref } }),
  ]);
  expect(
    (within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("restartRequired");
  finish?.();
  if (outcome === "success") {
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("notLoaded");
  } else {
    expect(await screen.findByText("Couldn't force shutdown session: exit not confirmed")).toBeTruthy();
    expect(
      (within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }) as HTMLButtonElement)
        .disabled,
    ).toBe(false);
  }
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
});

test.each([
  {
    name: "live session",
    ref: "local:live-delete",
    status: "idle" as const,
    session: { state: "idle" as const, live: true },
    offered: false,
  },
  {
    name: "ordinary non-crashed error",
    ref: "local:failed-delete",
    status: "errored" as const,
    session: { state: "errored" as const, live: false, failure: { cause_kind: "provider" as const } },
    offered: false,
  },
  {
    name: "confirmed-crashed session",
    ref: "local:crashed-delete",
    status: "errored" as const,
    session: { state: "errored" as const, live: false, failure: { cause_kind: "crashed" as const } },
    offered: true,
  },
])("Delete menu visibility for a $name", async ({ ref, status, session, offered }) => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse(ref, { status: { type: status } }));
  setLocation(ref, session);
  await threadsStore.getState().ensureThread(ref);

  renderWithToast(<SessionChrome ref={ref} />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  if (offered) expect(screen.getByRole("menuitem", { name: "Delete…" })).toBeTruthy();
  else expect(screen.queryByRole("menuitem", { name: "Delete…" })).toBeNull();
});

// The hub's force-stop contract rejects a descendant with "no direct daemon
// ownership claim" once its parent is gone; the menu still offers the action
// for a nested session so the user can see that rejection.
test.each(["subagent", "fork"])(
  "a nested %s session still offers Force shutdown and surfaces rejection",
  async (kind) => {
    const user = userEvent.setup();
    const ref = `local:nested-${kind}`;
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse(ref, {
        status: { type: "restartRequired" },
        evener: {
          ref,
          kind,
          parentRef: "local:parent",
          capabilities: { ...CAPABILITIES, shutdown: false },
          queue: { revision: 0 },
        },
      }),
    );
    fake.on("evener/thread/forceStop", () => {
      throw new Error("no direct daemon ownership claim");
    });
    setLocation(ref);
    await threadsStore.getState().ensureThread(ref);
    renderWithToast(<SessionChromeView ref={ref} />);
    await openActionMenu(user, "Force shutdown…");
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }));
    await waitFor(() =>
      expect(
        (within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }) as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    expect(screen.getAllByText("Couldn't force shutdown session: no direct daemon ownership claim")).toHaveLength(1);
  },
);

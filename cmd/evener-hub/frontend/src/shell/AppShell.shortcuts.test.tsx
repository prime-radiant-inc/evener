import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { initNotifications, resetNotificationsForTests } from "../notifications";
import * as composerFocus from "../panes/session/composer/composerFocus";
import type { SessionZoomParams } from "../panes/zoom/intent";
import { StubResizeObserver } from "../resizeObserverTestUtils";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import { resetAuthStatusesStoreForTests } from "../stores/authStatuses";
import { connectionStore } from "../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../stores/navigation/store";
import { prefsStore, resetPrefsStoreForTests } from "../stores/prefs";
import { resetSettingsHostForTests } from "../stores/settingsHost";
import { resetSettingsOverviewStoreForTests } from "../stores/settingsOverview";
import { FocusScope } from "../widgets/focusscope";
import { AppShell } from "./AppShell";
import {
  installLocationForRoute,
  installMobileViewport,
  installNeedsYouRows,
  LIVE_CYCLE_A,
  LIVE_CYCLE_B,
  navClient,
  navClientWithLive,
  rail,
  warmRoute,
} from "./appShellTestUtils";
import { closeCheatsheet } from "./cheatsheet/cheatsheetController";
import { focusedSessionPaneId, focusedSessionRef } from "./focusedSession";
import { resolveFocusedComposer } from "./holdhints/HoldHints";
import { closePalette, paletteStore } from "./palette/paletteController";
import { FINE_HOVER_POINTER_QUERY, MOBILE_QUERY, TABLET_QUERY } from "./useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

// Await the welcome/session panes' lazy-loaded modules ONCE up front so
// React.lazy resolves from a warm module cache - mirrors App.test.tsx's own
// beforeAll pattern for the same reason: the slow part of lazy-loading is
// the transform/import work, an awaitable completion, not something to race
// with a widened findBy deadline.
beforeAll(async () => {
  globalThis.ResizeObserver = StubResizeObserver;
  installLocalStorage(new MemoryStorage());
  await import("../panes/welcome/Welcome");
  await import("../panes/session/Session");
  await import("../panes/settings/Settings");
  await import("../panes/spawn/Spawn");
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
  paletteStore.setState({ open: false, query: "", searchFirst: false });
  closeCheatsheet();
  // Several tests below navigate to /settings/* and mount the real
  // HubSection, whose mount effect touches settingsOverviewStore for
  // real - same module-singleton reasoning as warmRoute's own reset (appShellTestUtils).
  resetSettingsOverviewStoreForTests();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

test('clicking "New session" navigates to /new and opens the spawn pane', async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  // Scope to the rail: Welcome also renders a "New session" button, and the
  // rail's floating action now carries the same accessible name ("New session")
  // instead of "+ New session".
  const button = await waitFor(() => rail().getByRole("button", { name: "New session" }));

  await user.click(button);

  expect(window.location.pathname).toBe("/new");
  // /new now opens the real spawn pane (the old "not available yet" welcome
  // fallback is gone) - its Start button proves the pane mounted.
  // The spawn pane's own submit verb is "Start" - it lives in the prompt
  // card's corner the way Send does in the composer, both surfaces being the
  // same shared card.
  expect(await screen.findByRole("button", { name: "Start" })).toBeTruthy();
});

// --- command palette wiring (this task) -------------------------------

test("Cmd+K opens the command palette from anywhere in the app", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  await user.keyboard("{Meta>}k{/Meta}");

  expect(await screen.findByRole("dialog", { name: "Command palette" })).toBeTruthy();
});

test("Ctrl+K opens the command palette", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  await user.keyboard("{Control>}k{/Control}");

  expect(await screen.findByRole("dialog", { name: "Command palette" })).toBeTruthy();
});

// --- Mod+I focuses the focused session pane's composer (UX fix) ----------

test("Mod+I focuses the focused session pane's composer", async () => {
  const user = userEvent.setup();
  const focusSpy = vi.spyOn(composerFocus, "requestComposerFocus");
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText(/loading transcript/i);

  await user.keyboard("{Meta>}i{/Meta}");

  expect(focusSpy).toHaveBeenCalledWith("local:ref_abc123", workspaceStore.getState().focusedPaneId);
  focusSpy.mockRestore();
});

test("Mod+I is a no-op when the focused pane isn't a session", async () => {
  const user = userEvent.setup();
  const focusSpy = vi.spyOn(composerFocus, "requestComposerFocus");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  await user.keyboard("{Meta>}i{/Meta}");

  expect(focusSpy).not.toHaveBeenCalled();
  focusSpy.mockRestore();
});

// SHOULD-FIX: Mod+I/Mod+J used to fire straight through an open modal - see
// AppShell.tsx's own "BLOCKER fix" comment above onKeyDown.

test("Mod+I is a no-op while the command palette is open", async () => {
  const user = userEvent.setup();
  const focusSpy = vi.spyOn(composerFocus, "requestComposerFocus");
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText(/loading transcript/i);
  await user.keyboard("{Meta>}k{/Meta}");
  await screen.findByRole("dialog", { name: "Command palette" });

  await user.keyboard("{Meta>}i{/Meta}");

  expect(focusSpy).not.toHaveBeenCalled();
  focusSpy.mockRestore();
});

test("Mod+I is a no-op while a Dialog/Sheet ([aria-modal=true]) is open", async () => {
  const focusSpy = vi.spyOn(composerFocus, "requestComposerFocus");
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText(/loading transcript/i);
  const modal = document.createElement("div");
  modal.setAttribute("aria-modal", "true");
  const focusTarget = document.createElement("button");
  modal.appendChild(focusTarget);
  document.body.appendChild(modal);
  focusTarget.focus();

  fireEvent.keyDown(focusTarget, { key: "i", metaKey: true });

  expect(focusSpy).not.toHaveBeenCalled();
  focusSpy.mockRestore();
  modal.remove();
});

// --- hold hints: the composer chip agrees with composer.focus on a cascade --

test("the composer hold-hint targets a focused cascade's leaf composer, not the neighbouring parent conversation", () => {
  // A parent conversation pane sits beside a focused cascade. composer.focus
  // (AppShell's registerAction) reads the FOCUSED session through
  // focusedSessionRef/focusedSessionPaneId, which name the cascade's LEAF -
  // so the hold-hint chip must anchor to that leaf's composer. Anchoring only
  // ordinary session panes (the pre-fix resolver) missed the cascade and fell
  // back to the first composer in the document, the parent's.
  const parent = document.createElement("div");
  parent.setAttribute("data-composer", "local:parent");
  const child = document.createElement("div");
  child.setAttribute("data-composer", "local:child");
  document.body.append(parent, child);
  const cascadeParams: SessionZoomParams = {
    ref: "local:child",
    source: { type: "session", params: { ref: "local:parent" } },
    edges: [],
  };
  workspaceStore.setState({
    panes: [
      { id: "pane_parent", type: "session", params: { ref: "local:parent" }, slot: "main" },
      { id: "pane_cascade", type: "sessionZoom", params: cascadeParams, slot: "secondary" },
    ],
    focusedPaneId: "pane_cascade",
  });
  try {
    // The shortcut focuses the cascade's leaf ref ...
    expect(focusedSessionRef()).toBe("local:child");
    // ... and the hint resolves to that same leaf's composer, not the parent's.
    expect(resolveFocusedComposer()).toBe(child);
  } finally {
    parent.remove();
    child.remove();
  }
});

test("the composer hold-hint targets the focused pane's composer when a pane and a cascade show the same conversation", () => {
  // An ordinary pane and a cascade column can both show the SAME conversation.
  // composer.focus addresses the focused session's ref AND pane id
  // (focusedSessionPaneId), so with the cascade focused the chip must anchor to
  // the cascade's composer, not the ordinary pane's - even though both anchors
  // carry the same ref and the ordinary pane's anchor comes first in document
  // order.
  const ordinary = document.createElement("div");
  ordinary.setAttribute("data-composer", "local:same");
  ordinary.setAttribute("data-composer-pane", "pane_ordinary");
  const cascade = document.createElement("div");
  cascade.setAttribute("data-composer", "local:same");
  cascade.setAttribute("data-composer-pane", "pane_cascade");
  document.body.append(ordinary, cascade);
  const cascadeParams: SessionZoomParams = {
    ref: "local:same",
    source: { type: "session", params: { ref: "local:same" } },
    edges: [],
  };
  workspaceStore.setState({
    panes: [
      { id: "pane_ordinary", type: "session", params: { ref: "local:same" }, slot: "main" },
      { id: "pane_cascade", type: "sessionZoom", params: cascadeParams, slot: "secondary" },
    ],
    focusedPaneId: "pane_cascade",
  });
  try {
    // The shortcut addresses the cascade's ref AND pane ...
    expect(focusedSessionRef()).toBe("local:same");
    expect(focusedSessionPaneId()).toBe("pane_cascade");
    // ... and the hint resolves to the cascade's composer, not the ordinary
    // pane's (the pre-fix resolver matched the ref alone and took the first).
    expect(resolveFocusedComposer()).toBe(cascade);
  } finally {
    ordinary.remove();
    cascade.remove();
  }
});

test("the composer hold-hint still falls back to the first composer when no session is focused", () => {
  const first = document.createElement("div");
  first.setAttribute("data-composer", "local:first");
  const second = document.createElement("div");
  second.setAttribute("data-composer", "local:second");
  document.body.append(first, second);
  try {
    // No session is focused (the reset workspace focuses none): the chord
    // no-ops, and the pre-change single-composer behavior (the first anchor)
    // holds.
    expect(focusedSessionRef()).toBeNull();
    expect(resolveFocusedComposer()).toBe(first);
  } finally {
    first.remove();
    second.remove();
  }
});

// --- Mod+J cycles needs-you sessions (UX fix) -----------------------------
// (needs-you rows are installed directly via installNeedsYouRows, not via fetch)

test("Mod+J opens the first needs-you session when nothing is focused", async () => {
  const user = userEvent.setup();
  installNeedsYouRows();
  const client = navClient();
  render(<AppShell client={client} />);
  await screen.findByText("No session open");
  await waitFor(() => expect(navigationStore.getState().resources).not.toBeNull());

  await user.keyboard("{Meta>}j{/Meta}");

  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:ny1" }));
});

test("Mod+J still works while an editor has focus", async () => {
  installNeedsYouRows();
  render(<AppShell client={navClient()} />);
  await waitFor(() => expect(connectionStore.getState().state).toBe("ready"));
  const editor = document.createElement("textarea");
  document.body.appendChild(editor);
  editor.focus();

  fireEvent.keyDown(editor, { key: "j", metaKey: true });

  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:ny1" }));
  editor.remove();
});

test("Mod+J cycles from the focused needs-you session to the next one, wrapping", async () => {
  const user = userEvent.setup();
  installNeedsYouRows();
  const client = navClient();
  window.history.pushState({}, "", "/s/local:ny2");
  installLocationForRoute("local:ny2");
  render(<AppShell client={client} />);
  await screen.findByText(/loading transcript/i);
  await waitFor(() => expect(navigationStore.getState().resources).not.toBeNull());
  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:ny2" }));
  expect(workspaceStore.getState().focusedPaneId).toBe(workspaceStore.getState().mainPane()?.id);

  await user.keyboard("{Meta>}j{/Meta}");

  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:ny1" }));
});

test("clicking any [data-search-trigger] element opens the command palette", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  // Any element in the app can mark itself as a search trigger; the global
  // listener AppShell installs opens the palette on its click.
  const trigger = document.createElement("button");
  trigger.setAttribute("data-search-trigger", "");
  trigger.textContent = "Search";
  document.body.appendChild(trigger);
  await user.click(trigger);

  expect(await screen.findByRole("dialog", { name: "Command palette" })).toBeTruthy();
  trigger.remove();
});

test("clicking the rail's own Search button opens the command palette", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  // The real shipped affordance, not a synthetic stand-in: the rail header's
  // icon-only Search button is the app's one clickable way into the palette,
  // so the wiring between it and the global listener is worth an end-to-end
  // assertion of its own.
  await user.click(await screen.findByTestId("rail-search"));

  expect(await screen.findByRole("dialog", { name: "Command palette" })).toBeTruthy();
  expect(paletteStore.getState().searchFirst).toBe(false);
});

test("tablet split with fine pointer: Board Search button uses searchFirst so unmatched slash paths stay open and do not send", async () => {
  vi.stubGlobal("matchMedia", ((query: string) => ({
    matches: query === MOBILE_QUERY || query === TABLET_QUERY || query === FINE_HOVER_POINTER_QUERY,
    media: query,
    addEventListener() {},
    removeEventListener() {},
    onchange: null,
    addListener() {},
    removeListener() {},
    dispatchEvent: () => false,
  })) as typeof window.matchMedia);

  const user = userEvent.setup();
  const client = navClient();
  client.on("evener/search", () => ({ live: [], past: [] }));
  client.on("turn/start", (params) => ({
    receipt: {
      clientMutationId: params.clientMutationId,
      disposition: "applied",
      threadId: "thr_abc123",
      projectionState: "reflected",
    },
    turn: { id: "turn_slash", status: "inProgress", itemsView: "" },
  }));
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={client} />);

  const railSearch = await screen.findByTestId("rail-search");
  await user.click(railSearch);

  const palette = await screen.findByRole("dialog", { name: "Command palette" });
  expect(paletteStore.getState().searchFirst).toBe(true);

  await user.type(within(palette).getByRole("combobox"), "/tmp/build.log");
  await waitFor(() => expect(client.calls.some((call) => call.method === "evener/search")).toBe(true));
  await user.keyboard("{Enter}");

  expect(screen.getByRole("dialog", { name: "Command palette" })).toBeTruthy();
  expect(client.calls.some((call) => call.method === "turn/start")).toBe(false);

  // Dismissing restores focus back to the Board Search trigger (proving AppShell's
  // click handler focused the trigger before opening the palette).
  await user.click(within(palette).getByRole("button", { name: "Close" }));
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();
  expect(document.activeElement).toBe(railSearch);
});

test("mobile: dismissing the command palette opened via Ctrl+K from the Sessions drawer filter restores focus and keeps Tab inside the drawer", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={navClient()} />);
  const sessionsButton = await screen.findByRole("button", { name: "Sessions" });
  await user.click(sessionsButton);

  const drawer = await screen.findByRole("dialog", { name: "Sessions" });
  expect(within(drawer).queryByTestId("rail-search")).toBeNull();
  const filterInput = within(drawer).getByTestId("rail-filter");
  expect(filterInput).toBe(within(drawer).getByRole("searchbox"));

  await user.click(filterInput);
  await user.keyboard("{Control>}k{/Control}");
  const palette = await screen.findByRole("dialog", { name: "Command palette" });
  expect(drawer.compareDocumentPosition(palette) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);

  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();
  expect(screen.getByRole("dialog", { name: "Sessions" })).toBe(drawer);
  expect(document.activeElement).toBe(filterInput);

  await user.tab();
  expect(drawer.contains(document.activeElement)).toBe(true);
  await user.tab({ shift: true });
  expect(drawer.contains(document.activeElement)).toBe(true);
  await user.tab({ shift: true });
  await user.tab({ shift: true });
  expect(drawer.contains(document.activeElement)).toBe(true);
  expect(document.activeElement).not.toBe(sessionsButton);
});

test("desktop: opening Command palette from inside Keyboard shortcuts places it after the shortcuts dialog in DOM order", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  await user.keyboard("{Control>}/{/Control}");
  const cheatsheet = await screen.findByRole("dialog", { name: "Keyboard shortcuts" });

  await user.keyboard("{Control>}k{/Control}");
  const palette = await screen.findByRole("dialog", { name: "Command palette" });
  expect(cheatsheet.compareDocumentPosition(palette) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);

  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();
  expect(screen.getByRole("dialog", { name: "Keyboard shortcuts" })).toBe(cheatsheet);
});

// FIX 1 (real-browser bug): Settings' Escape/close used to call
// workspaceStore.closePane directly, which replaces the main pane with
// welcome IN THE STORE but leaves window.location.pathname on /settings/* -
// so AppShell's own route-reconciliation effect (routePlacementIsApplied /
// openRouteAsPane above) sees the URL still asking for settings, decides
// placement has drifted, and reinstates the settings pane right back into
// main. A pane-store-only assertion (Settings.test.tsx's own unit tests)
// can't see this at all, because nothing there mounts AppShell's
// reconciliation effect - hence this integration test through the real
// shell, matching needsYouCycle.ts's own documented rationale for routing
// exits through navigate()/paneToURL rather than poking the store.
test("Escape closes Settings even when focus never entered the pane (gear-click leaves focus in the rail)", async () => {
  window.history.pushState({}, "", "/settings");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByRole("navigation", { name: "Settings sections" });

  // The real-browser repro: focus sits outside the settings subtree (the
  // gear button / body), so a React onKeyDown scoped to the pane's div
  // never fires. The exit must listen at the document level.
  fireEvent.keyDown(document.body, { key: "Escape" });

  await screen.findByText("No session open");
  expect(workspaceStore.getState().mainPane()?.type).not.toBe("settings");
});

test("Escape in Settings exits to welcome and the URL stays there, not reinstated by route reconciliation", async () => {
  window.history.pushState({}, "", "/settings");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByRole("navigation", { name: "Settings sections" });

  fireEvent.keyDown(screen.getByRole("button", { name: "Appearance" }), { key: "Escape" });

  await screen.findByText("No session open");
  expect(window.location.pathname).toBe("/");
  expect(workspaceStore.getState().mainPane()?.type).not.toBe("settings");
  // Give the reconciliation effect a chance to run again (it fires off the
  // pathname/tree/workspacePanes deps below) and confirm it did NOT undo it.
  await waitFor(() => {
    expect(workspaceStore.getState().mainPane()?.type).not.toBe("settings");
  });
  expect(screen.queryByRole("navigation", { name: "Settings sections" })).toBeNull();
});

// --- Alt+ArrowLeft/Right session-pane cycling (webui-keybindings-p3 Task 1)
//
// AppShell registers session.next/session.previous against the keybindings
// registry (desktop only - the rail.toggle inertness pattern); the actions
// drive workspaceStore.focusPane through shell/sessionCycle.ts. These tests
// pin the WIRING (real dispatcher, real defaults, real shell); the cycling
// order/wrap/no-op semantics themselves are sessionCycle.test.ts's.

test("Alt+ArrowRight/Left cycle the open session panes through the shell, wrapping", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  let a = "";
  let b = "";
  act(() => {
    a = workspaceStore.getState().openPane("session", { ref: "local:cycle-a" });
    b = workspaceStore.getState().openPane("session", { ref: "local:cycle-b" });
    workspaceStore.getState().focusPane(a);
  });
  await waitFor(() => expect(workspaceStore.getState().panes).toHaveLength(2));

  await user.keyboard("{Alt>}{ArrowRight}{/Alt}");
  expect(workspaceStore.getState().focusedPaneId).toBe(b);

  // Wrap: the last session pane's next is the first.
  await user.keyboard("{Alt>}{ArrowRight}{/Alt}");
  expect(workspaceStore.getState().focusedPaneId).toBe(a);

  await user.keyboard("{Alt>}{ArrowLeft}{/Alt}");
  expect(workspaceStore.getState().focusedPaneId).toBe(b);
});

test("Alt+Arrow cycling is a no-op with a single session pane open", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  let only = "";
  act(() => {
    only = workspaceStore.getState().openPane("session", { ref: "local:cycle-only" });
  });
  await waitFor(() => expect(workspaceStore.getState().panes).toHaveLength(1));

  await user.keyboard("{Alt>}{ArrowRight}{/Alt}");
  expect(workspaceStore.getState().focusedPaneId).toBe(only);
  await user.keyboard("{Alt>}{ArrowLeft}{/Alt}");
  expect(workspaceStore.getState().focusedPaneId).toBe(only);
});

test("Alt+Arrow cycling is suppressed from an editable target", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  let a = "";
  act(() => {
    a = workspaceStore.getState().openPane("session", { ref: "local:cycle-a" });
    workspaceStore.getState().openPane("session", { ref: "local:cycle-b" });
    workspaceStore.getState().focusPane(a);
  });
  await waitFor(() => expect(workspaceStore.getState().panes).toHaveLength(2));

  const input = document.createElement("input");
  document.body.appendChild(input);
  input.focus();
  try {
    await user.keyboard("{Alt>}{ArrowRight}{/Alt}");
    expect(workspaceStore.getState().focusedPaneId).toBe(a);
  } finally {
    input.remove();
  }
});

test("mobile: Alt+Arrow cycling registers nothing and is inert", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  let a = "";
  act(() => {
    a = workspaceStore.getState().openPane("session", { ref: "local:cycle-a" });
    workspaceStore.getState().openPane("session", { ref: "local:cycle-b" });
    workspaceStore.getState().focusPane(a);
  });
  await waitFor(() => expect(workspaceStore.getState().panes).toHaveLength(2));

  await user.keyboard("{Alt>}{ArrowRight}{/Alt}");
  expect(workspaceStore.getState().focusedPaneId).toBe(a);
  vi.unstubAllGlobals();
});

// --- Alt+Shift+ArrowRight/Left live-session navigation
//
// AppShell registers session.liveNext/session.livePrevious against the
// keybindings registry; the actions navigate across the rail's live section
// in server order through shell/rail/liveSessionCycle.ts. These tests pin
// the WIRING (real dispatcher, real defaults, real shell); the cycling
// order/wrap/no-op semantics themselves are liveSessionCycle.test.ts's.

test("Alt+Shift+ArrowRight/Left navigate across the rail's live sessions, wrapping", async () => {
  const user = userEvent.setup();
  render(<AppShell client={navClientWithLive([LIVE_CYCLE_A, LIVE_CYCLE_B])} />);
  await rail().findByText("Live A");

  await user.click(rail().getByText("Live A"));
  expect(window.location.pathname).toBe("/s/local%3Alive-a");
  await waitFor(() => {
    expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:live-a" });
  });

  await user.keyboard("{Alt>}{Shift>}{ArrowRight}{/Shift}{/Alt}");
  expect(window.location.pathname).toBe("/s/local%3Alive-b");
  expect((window.history.state as Record<string, unknown> | null)?.__evenerAttention).toBeUndefined();
  expect(workspaceStore.getState().panes.some((pane) => pane.slot === "parked")).toBe(false);

  // Wrap: the last live session's next is the first.
  await user.keyboard("{Alt>}{Shift>}{ArrowRight}{/Shift}{/Alt}");
  expect(window.location.pathname).toBe("/s/local%3Alive-a");
  expect((window.history.state as Record<string, unknown> | null)?.__evenerAttention).toBeUndefined();
  expect(workspaceStore.getState().panes.some((pane) => pane.slot === "parked")).toBe(false);

  await user.keyboard("{Alt>}{Shift>}{ArrowLeft}{/Shift}{/Alt}");
  expect(window.location.pathname).toBe("/s/local%3Alive-b");
  expect((window.history.state as Record<string, unknown> | null)?.__evenerAttention).toBeUndefined();
  expect(workspaceStore.getState().panes.some((pane) => pane.slot === "parked")).toBe(false);
});

test("Alt+Shift+Arrow live-session navigation is suppressed from an editable target", async () => {
  const user = userEvent.setup();
  render(<AppShell client={navClientWithLive([LIVE_CYCLE_A, LIVE_CYCLE_B])} />);
  await rail().findByText("Live A");

  await user.click(rail().getByText("Live A"));
  expect(window.location.pathname).toBe("/s/local%3Alive-a");

  const input = document.createElement("input");
  document.body.appendChild(input);
  // Focus leaves the rail row the click focused, which the tree tracks.
  act(() => input.focus());
  try {
    await user.keyboard("{Alt>}{Shift>}{ArrowRight}{/Shift}{/Alt}");
    expect(window.location.pathname).toBe("/s/local%3Alive-a");
  } finally {
    input.remove();
  }
});

test("mobile: Alt+Shift+Arrow live-session navigation registers nothing and is inert", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  render(<AppShell client={navClientWithLive([LIVE_CYCLE_A, LIVE_CYCLE_B])} />);
  await rail().findByText("Live A");

  await user.click(rail().getByText("Live A"));
  expect(window.location.pathname).toBe("/s/local%3Alive-a");

  await user.keyboard("{Alt>}{Shift>}{ArrowRight}{/Shift}{/Alt}");
  expect(window.location.pathname).toBe("/s/local%3Alive-a");
  vi.unstubAllGlobals();
});

// --- keybinding chord policy: editable targets, modals, claimed events, IME ---

// A focused plain <input> appended beside the shell: the editable target the
// editable-policy tests fire their chords from. Returns a cleanup.
function focusedInput(): { input: HTMLInputElement; remove: () => void } {
  const input = document.createElement("input");
  document.body.appendChild(input);
  input.focus();
  return { input, remove: () => input.remove() };
}

// An [aria-modal="true"] stand-in for an OverlayPanel Dialog/Sheet, with a
// focusable element inside so chords can be fired from within it.
async function openFakeModal(): Promise<{
  modal: HTMLElement;
  inside: HTMLButtonElement;
  close: () => Promise<void>;
}> {
  const modal = document.createElement("div");
  modal.setAttribute("aria-modal", "true");
  const inside = document.createElement("button");
  modal.appendChild(inside);
  // The shell's needs-you controller observes aria-modal and publishes a
  // snapshot, so inserting or removing this stand-in updates React. Outside
  // act that update lands after the test's last flush and React reports it as
  // an unwrapped update, which fails the test for the harness rather than for
  // the chord behavior under test.
  await act(async () => {
    document.body.appendChild(modal);
  });
  inside.focus();
  return {
    modal,
    inside,
    close: () =>
      act(async () => {
        modal.remove();
      }),
  };
}

test("Mod+K fires while an input is focused", async () => {
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  const { input, remove } = focusedInput();

  fireEvent.keyDown(input, { key: "k", metaKey: true });

  expect(await screen.findByRole("dialog", { name: "Command palette" })).toBeTruthy();
  remove();
});

test("Mod+I fires while an input is focused", async () => {
  const focusSpy = vi.spyOn(composerFocus, "requestComposerFocus");
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText(/loading transcript/i);
  const { input, remove } = focusedInput();

  fireEvent.keyDown(input, { key: "i", metaKey: true });

  expect(focusSpy).toHaveBeenCalledWith("local:ref_abc123", workspaceStore.getState().focusedPaneId);
  remove();
});

// settings.open (Phase 4a, the p4 plan's Design decision 2): ⌘, runs exactly
// what the palette's "settings" command runs - navigate("/settings") - and
// fires from editable targets (⌘, never collides with typing).
test("Mod+, opens the Settings pane while an input is focused", async () => {
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  const { input, remove } = focusedInput();

  fireEvent.keyDown(input, { key: ",", metaKey: true });

  await waitFor(() => expect(workspaceStore.getState().mainPane()?.type).toBe("settings"));
  expect(window.location.pathname).toBe("/settings");
  remove();
});

test("Mod+B is suppressed from editable targets (Ctrl+B keeps its emacs meaning)", async () => {
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  const { input, remove } = focusedInput();

  const metaEvent = new KeyboardEvent("keydown", { key: "b", metaKey: true, bubbles: true, cancelable: true });
  act(() => {
    input.dispatchEvent(metaEvent);
  });
  const ctrlEvent = new KeyboardEvent("keydown", { key: "b", ctrlKey: true, bubbles: true, cancelable: true });
  act(() => {
    input.dispatchEvent(ctrlEvent);
  });

  expect(prefsStore.getState().sidebarHidden).toBe(false);
  // A suppressed binding claims nothing: the text field's own Ctrl+B behavior
  // (cursor back) must not be preventDefault'd either.
  expect(metaEvent.defaultPrevented).toBe(false);
  expect(ctrlEvent.defaultPrevented).toBe(false);
  remove();
});

test("Mod+K fired while the palette is already open re-opens it (the deliberate exemption)", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  await user.keyboard("{Meta>}k{/Meta}");
  await screen.findByRole("dialog", { name: "Command palette" });
  const openSeq = paletteStore.getState().openSeq;

  await user.keyboard("{Meta>}k{/Meta}");

  // Every openPalette() call bumps openSeq - the remount-on-open contract the
  // exemption exists to preserve (paletteController.ts's own comment).
  expect(paletteStore.getState().openSeq).toBe(openSeq + 1);
  expect(screen.getByRole("dialog", { name: "Command palette" })).toBeTruthy();
});

test("Mod+K and Mod+B still fire while an [aria-modal] dialog is open", async () => {
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  const { inside, close } = await openFakeModal();

  fireEvent.keyDown(inside, { key: "k", metaKey: true });
  expect(await screen.findByRole("dialog", { name: "Command palette" })).toBeTruthy();

  act(() => closePalette());
  inside.focus();
  fireEvent.keyDown(inside, { key: "b", metaKey: true });
  expect(prefsStore.getState().sidebarHidden).toBe(true);
  await close();
});

test("Mod+I and Mod+J are suppressed while an [aria-modal] dialog is open", async () => {
  const focusSpy = vi.spyOn(composerFocus, "requestComposerFocus");
  installNeedsYouRows();
  window.history.pushState({}, "", "/s/local:ref_abc123");
  installLocationForRoute("local:ref_abc123");
  render(<AppShell client={navClient()} />);
  await screen.findByText(/loading transcript/i);
  const { inside, close } = await openFakeModal();

  fireEvent.keyDown(inside, { key: "i", metaKey: true });
  fireEvent.keyDown(inside, { key: "j", metaKey: true });

  expect(focusSpy).not.toHaveBeenCalled();
  expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:ref_abc123" });
  await close();
});

test("Mod+, is suppressed while an [aria-modal] dialog is open (allowInModal: false)", async () => {
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  const { inside, close } = await openFakeModal();

  fireEvent.keyDown(inside, { key: ",", metaKey: true });

  expect(workspaceStore.getState().mainPane()?.type).not.toBe("settings");
  expect(window.location.pathname).not.toBe("/settings");
  await close();
});

test("an isComposing keydown is ignored (IME input never triggers a chord)", async () => {
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");

  fireEvent.keyDown(window, { key: "k", metaKey: true, isComposing: true });

  expect(screen.queryByRole("dialog")).toBeNull();
  expect(paletteStore.getState().open).toBe(false);
});

test("Escape claimed by an earlier handler (defaultPrevented) does not close Settings", async () => {
  window.history.pushState({}, "", "/settings");
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByRole("navigation", { name: "Settings sections" });
  const claimEscape = (event: globalThis.KeyboardEvent) => {
    if (event.key === "Escape") event.preventDefault();
  };
  document.addEventListener("keydown", claimEscape, true);

  try {
    fireEvent.keyDown(document.body, { key: "Escape" });
    expect(workspaceStore.getState().mainPane()?.type).toBe("settings");
  } finally {
    document.removeEventListener("keydown", claimEscape, true);
  }

  // Mechanism check: with the claiming handler gone, the same Escape DOES
  // close the pane - the suppression above was the gate, not a dead chord.
  fireEvent.keyDown(document.body, { key: "Escape" });
  await screen.findByText("No session open");
  expect(workspaceStore.getState().mainPane()?.type).not.toBe("settings");
});

test("FocusScope Tab cycling from a text field is unaffected by the dispatcher", async () => {
  const user = userEvent.setup();
  render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText("No session open");
  render(
    <FocusScope trap>
      <input aria-label="Field" />
      <button type="button">After</button>
    </FocusScope>,
  );

  const field = screen.getByRole("textbox", { name: "Field" });
  field.focus();
  await user.tab();
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "After" }));
  // Trapped: Tabbing past the last tabbable loops back to the first.
  await user.tab();
  expect(document.activeElement).toBe(field);
});

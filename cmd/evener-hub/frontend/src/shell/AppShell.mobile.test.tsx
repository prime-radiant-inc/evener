import "../panes/session/testing/editorGeometry";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import type { NavigationReadParams, NavigationSessionLocation } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { initNotifications, resetNotificationsForTests } from "../notifications";
import { OpenTranscriptButton, openTranscript } from "../panes/session/transcript/openTranscript";
import { StubResizeObserver } from "../resizeObserverTestUtils";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import { resetAuthStatusesStoreForTests } from "../stores/authStatuses";
import { connectionStore } from "../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../stores/navigation/store";
import { prefsStore, resetPrefsStoreForTests } from "../stores/prefs";
import { activityDetailsThread, answerActivityRead } from "../stores/sessionActivityTestUtils";
import { resetSettingsHostForTests } from "../stores/settingsHost";
import { resetSettingsOverviewStoreForTests } from "../stores/settingsOverview";
import { initTranscriptDisplay } from "../stores/transcriptDisplay";
import { emptyStateReasons } from "../widgets/emptystate/emptyStateTestUtils";
import { AppShell } from "./AppShell";
import { activitySidebarStore } from "./activitybar/activitySidebarStore";
import { openActivityJob } from "./activitybar/openActivityJob";
import {
  findShellLandmark,
  installLocation,
  installLocationForRoute,
  installMobileViewport,
  installSwitchableViewport,
  locationForRoute,
  navClient,
  navigationRead,
  threadStartResponse,
  warmRoute,
} from "./appShellTestUtils";
import { openAttentionSession } from "./attentionHistory";
import { paletteStore } from "./palette/paletteController";
import { navigate, OVERVIEW_HISTORY_KEY } from "./routing";
import { getDockviewApi, resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

const paneFor = (ref: string) =>
  workspaceStore.getState().panes.find((p) => (p.params as { ref?: string }).ref === ref);

test("marks the workspace root for native iPhone capability detection", () => {
  const index = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "../../index.html"), "utf8");
  const document = new DOMParser().parseFromString(index, "text/html");
  expect(document.getElementById("root")?.hasAttribute("data-iphone-host-capabilities")).toBe(true);
});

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
  // DockRegion lazy-loads DockHost (dockview is dead weight on the mobile
  // path) - pre-warmed for the same reason as the two panes above.
  await import("./DockHost");

  // Then render each pane once, for the React.lazy half of the cost - see
  // warmRoute (appShellTestUtils). Awaiting real completion, in a hook whose ceiling is a
  // tripwire, rather than spending it inside a test's assertion window.
  await warmRoute("/", (wait) => findShellLandmark("welcome", wait));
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
  initTranscriptDisplay();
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

// --- useKeyboardInset wiring (pins the AppShell -> hook call) --------------
// The hook's own tests pin that it sets --keyboard-inset given a visualViewport,
// and the CSS test above pins that the mobile .shell rule consumes it, but
// nothing connects the two through the real component: jsdom has no
// visualViewport, so every AppShell render in this file never exercises it.
// This test stubs one and renders the real AppShell to close that gap.

// A real EventTarget so the hook's add/removeEventListener round-trips; the
// hook reads height/offsetTop/scale off the same object.
class FakeVisualViewport extends EventTarget {
  height: number;
  offsetTop = 0;
  scale = 1;

  constructor(height = 768) {
    super();
    this.height = height;
  }
}

test("AppShell mounts useKeyboardInset, so a visualViewport resize sets --keyboard-inset on the root", async () => {
  const fake = new FakeVisualViewport(768);
  vi.stubGlobal("visualViewport", fake);
  Object.defineProperty(window, "innerHeight", { value: 768, configurable: true, writable: true });
  const { unmount } = render(<AppShell client={new FakeClient("ready")} />);
  // Mount sets the initial value (0px: the fake viewport covers the layout).
  expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");
  // Keyboard opens: visualViewport shrinks; the hook writes the occluded strip.
  fake.height = 400;
  fake.dispatchEvent(new Event("resize"));
  expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("368px");
  unmount();
  vi.unstubAllGlobals();
});

test("AppShell passes its mobile shell ref to useKeyboardInset so 100dvh standalone height beats a shorter clientHeight", () => {
  const fake = new FakeVisualViewport(951);
  vi.stubGlobal("visualViewport", fake);
  vi.stubGlobal("innerWidth", 669);
  installMobileViewport();
  Object.defineProperty(window, "innerHeight", { value: 951, configurable: true, writable: true });
  Object.defineProperty(document.documentElement, "clientHeight", { value: 869, configurable: true });
  const { container, unmount } = render(<AppShell client={new FakeClient("ready")} />);
  try {
    const shell = container.querySelector<HTMLElement>("[data-mobile]");
    expect(shell).not.toBeNull();
    vi.spyOn(shell!, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 0, 669, 951));

    // Under iOS Duo black-translucent portrait, the 100dvh mobile shell is 951px
    // while documentElement.clientHeight stays 869px. Keyboard shrinking
    // visualViewport to 600px must report 351px (951 - 600), not 269px (869 - 600).
    fake.height = 600;
    fake.dispatchEvent(new Event("resize"));
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("351px");
  } finally {
    unmount();
    Reflect.deleteProperty(document.documentElement, "clientHeight");
    vi.unstubAllGlobals();
  }
});

test("ordinary mobile Sessions opens the panel without publishing a route transition", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  installLocationForRoute("local:origin");
  window.history.pushState({}, "", "/s/local%3Aorigin");
  const client = navClient();
  client.on("thread/read", () => ({ thread: threadStartResponse("local:origin").thread }));
  const user = userEvent.setup();
  render(<AppShell client={client} />);
  await screen.findByRole("textbox", { name: "Message" });
  expect(workspaceStore.getState().mainPane()).toMatchObject({
    type: "session",
    params: { ref: "local:origin" },
  });
  expect(window.location.pathname).toBe("/s/local%3Aorigin");
  expect(getDockviewApi()).toBeNull();

  const events: { method: "push" | "replace"; path: string }[] = [];
  const pushState = window.history.pushState.bind(window.history);
  const replaceState = window.history.replaceState.bind(window.history);
  const push = vi.spyOn(window.history, "pushState").mockImplementation((...args) => {
    pushState(...args);
    events.push({ method: "push", path: window.location.pathname });
  });
  const replace = vi.spyOn(window.history, "replaceState").mockImplementation((...args) => {
    replaceState(...args);
    events.push({ method: "replace", path: window.location.pathname });
  });
  try {
    await user.click(screen.getByRole("button", { name: /^Sessions/ }));
    await screen.findByRole("dialog", { name: "Sessions" });
    expect(window.location.pathname).toBe("/s/local%3Aorigin");
    expect(screen.queryByRole("button", { name: "Back" })).toBeNull();
    expect(events).toEqual([]);
  } finally {
    push.mockRestore();
    replace.mockRestore();
  }
});

test("the iPhone Sessions drawer hands off hub selection and accepts a native route in place", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const messages: unknown[] = [];
  vi.stubGlobal("ReactNativeWebView", { postMessage: (json: string) => messages.push(JSON.parse(json)) });
  const ref = "local:from-alert";
  const sessionPath = `/s/${encodeURIComponent(ref)}`;
  installLocationForRoute(ref);
  window.history.replaceState({}, "", sessionPath);
  const client = navClient();
  client.on("thread/read", () => ({ thread: threadStartResponse(ref).thread }));
  try {
    render(<AppShell client={client} />);
    const composer = await screen.findByRole("textbox", { name: "Message" });
    expect(document.body.dataset.iphoneGlass).toBe("opaque");
    const setGlass = (glass: boolean) =>
      window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify({ type: "material", glass }) }));
    setGlass(true);
    expect(document.body.dataset.iphoneGlass).toBe("regular");
    setGlass(false);
    expect(document.body.dataset.iphoneGlass).toBe("opaque");
    await userEvent.type(composer, "z");
    expect(messages).toContainEqual({ type: "editing", active: true });
    await userEvent.click(screen.getByRole("button", { name: /^Sessions/ }));
    expect(messages).toContainEqual({ type: "editing", active: false });
    act(() => prefsStore.getState().setTheme("dark"));
    expect(messages).toContainEqual({ type: "appearance", dark: true });
    act(() => prefsStore.getState().setTheme("light"));
    expect(messages.at(-1)).toEqual({ type: "appearance", dark: false });
    await userEvent.click(await screen.findByRole("button", { name: "Hubs on this iPhone" }));
    expect(messages).toContainEqual({
      type: "ready",
      capabilities: ["incomingShare", "incomingShareFiles", "needsYouNavigation"],
    });
    expect(messages).toContainEqual({ type: "hubMenu" });

    const launcher = "/new?dir=%2Fwork&prompt=Review+the+changes";
    const data = JSON.stringify({ type: "navigate", path: launcher });
    act(() => {
      window.dispatchEvent(new MessageEvent("message", { data, origin: "https://another.site" }));
    });
    expect(window.location.pathname).toBe(sessionPath);
    act(() => {
      window.dispatchEvent(new MessageEvent("message", { data }));
    });
    expect(await screen.findByRole("button", { name: "Start" })).toBeTruthy();
    expect(screen.getByRole("textbox", { name: "Prompt" }).textContent).toBe("Review the changes");
    expect(window.location.search).toBe(launcher.slice("/new".length));
    expect(messages).toContainEqual({ type: "route", path: launcher });
    for (const host of ["desk", "studio"]) {
      const path = `/settings/credentials?host=${host}`;
      act(() => navigate(path));
      await waitFor(() => expect(messages).toContainEqual({ type: "route", path }));
    }
    act(() => {
      window.dispatchEvent(
        new MessageEvent("message", { data: JSON.stringify({ type: "navigate", path: sessionPath }) }),
      );
    });
    await screen.findByRole("textbox", { name: "Message" });
    expect(messages.filter((message) => (message as { type: string }).type === "route").at(-1)).toEqual({
      type: "route",
      path: sessionPath,
    });
  } finally {
    agent.mockRestore();
  }
});

test.each(["mount", "tap"])("an iPhone Needs you %s opens the palette and consumes the alert intent", async (entry) => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const messages: unknown[] = [];
  vi.stubGlobal("ReactNativeWebView", { postMessage: (json: string) => messages.push(JSON.parse(json)) });
  const path = "/?attention=needs-you";
  const sessionPath = "/s/local%3Aorigin";
  const client = navClient();
  installLocationForRoute("local:origin");
  client.on("thread/read", () => ({ thread: threadStartResponse("local:origin").thread }));
  window.history.replaceState({}, "", entry === "mount" ? path : sessionPath);
  try {
    render(<AppShell client={client} />);
    if (entry === "tap") {
      await screen.findByRole("textbox", { name: "Message" });
      messages.length = 0;
      act(() =>
        window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify({ type: "navigate", path }) })),
      );
    }
    await screen.findByRole("combobox", { name: "Search sessions and commands" });
    expect(window.location.search).toBe("");
    const visiblePath = entry === "mount" ? "/" : sessionPath;
    expect(window.location.pathname).toBe(visiblePath);
    expect(messages).toContainEqual({ type: "route", path: visiblePath });
  } finally {
    agent.mockRestore();
  }
});

test("mobile unencoded session mount still reconciles later location ownership", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  installLocationForRoute("local:origin");
  window.history.pushState({}, "", "/s/local:origin");
  const client = navClient();
  client.on("thread/read", () => ({ thread: threadStartResponse("local:origin").thread }));
  render(<AppShell client={client} />);
  await screen.findByRole("textbox", { name: "Message" });
  expect(window.location.pathname).toBe("/s/local%3Aorigin");
  expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:origin" });

  act(() => installLocationForRoute("local:origin", "local:owner"));
  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:owner" }));
  expect(paneFor("local:origin")).toMatchObject({ type: "session", slot: "secondary" });
  expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("local:origin")?.id);
  expect(window.location.pathname).toBe("/s/local%3Aorigin");
});

test.each(["phone", "desktop"])(
  "%s keeps an opened child focused after the already placed parent location settles",
  async (host) => {
    if (host === "phone") {
      vi.stubGlobal("innerWidth", 390);
      installMobileViewport();
    }
    let releaseLocation = () => {};
    const locationReady = new Promise<void>((resolve) => {
      releaseLocation = resolve;
    });
    const client = navClient();
    // Opening the child conversation makes the phone's URL sync publish the
    // child's own /s/{ref} route, so its location must say the child is
    // nested under the settled owner - the same ancestry the thread fixtures
    // describe - or the route placement would treat it as a top-level session.
    installLocationForRoute("local:child");
    client.on("evener/navigation/read", async (params) => {
      if (params.resource === "location" && params.ref === "local:owner") await locationReady;
      return navigationRead(params);
    });
    client.on("thread/read", ({ ref }) => activityDetailsThread(ref, { name: ref }));
    client.on("thread/unsubscribe", () => ({}));
    client.on("evener/thread/activity/read", answerActivityRead);
    const user = userEvent.setup();
    render(
      <>
        <AppShell client={client} />
        <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" label="Open child" />
      </>,
    );
    await findShellLandmark("welcome");
    act(() => {
      workspaceStore.getState().openPane("session", { ref: "local:owner" });
      navigate("/s/local%3Aowner");
    });
    await screen.findByRole("textbox", { name: "Message" });
    await waitFor(() =>
      expect(client.calls).toContainEqual(
        expect.objectContaining({
          method: "evener/navigation/read",
          params: expect.objectContaining({ resource: "location", ref: "local:owner" }),
        }),
      ),
    );
    await act(async () => {
      releaseLocation();
      await navigationStore.getState().lookupLocation("local:owner");
    });
    const owner = workspaceStore.getState().mainPane();
    expect(owner?.params).toEqual({ ref: "local:owner" });
    await user.click(screen.getByRole("button", { name: "Open child" }));
    const child = paneFor("local:child");
    expect(child).toMatchObject({ type: "session", params: { ref: "local:child" } });
    expect(workspaceStore.getState().focusedPaneId).toBe(child?.id);
    expect(workspaceStore.getState().mainPane()).toEqual(owner);
    // On the phone the address bar names the focused conversation pane; the
    // desktop host never publishes a URL, so the owner's route stays.
    expect(window.location.pathname).toBe(host === "phone" ? "/s/local%3Achild" : "/s/local%3Aowner");
  },
);

// Back from a child opened on phone uses StackHost's own history. The walk
// below covers children opened on desktop, where the host swap discards it.
test("phone Back from an opened child returns to its owner", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  const client = navClient();
  // The child conversation pane has a deep link, and the phone's URL sync
  // publishes it when the child is opened, so the child's location must be
  // loaded and say it is nested under its owner.
  installLocationForRoute("local:child");
  client.on("thread/read", ({ ref }) => {
    if (ref !== "local:owner" && ref !== "local:child") {
      throw new Error(`Unexpected transcript ref: ${ref}`);
    }
    return { thread: { ...threadStartResponse(ref).thread, name: ref } };
  });
  window.history.pushState({}, "", "/s/local%3Aowner");
  const user = userEvent.setup();
  render(
    <>
      <AppShell client={client} />
      <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" label="Open child" />
    </>,
  );
  await screen.findByRole("textbox", { name: "Message" });
  const owner = paneFor("local:owner");
  expect(owner).toMatchObject({ type: "session", slot: "main", params: { ref: "local:owner" } });
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(owner?.id));
  expect(getDockviewApi()).toBeNull();

  await user.click(screen.getByRole("button", { name: "Open child" }));
  const child = paneFor("local:child");
  expect(child).toMatchObject({ type: "session", params: { ref: "local:child" } });
  expect(workspaceStore.getState().focusedPaneId).toBe(child?.id);
  expect(workspaceStore.getState().mainPane()).toEqual(owner);
  const back = await screen.findByRole("button", { name: "Back" });
  await waitFor(() => expect(screen.getByTestId("topbar-title").textContent).toBe("local:child"));
  expect(window.location.pathname).toBe("/s/local%3Achild");

  await user.click(back);
  expect(workspaceStore.getState().focusedPaneId).toBe(owner?.id);
  expect(screen.getByTestId("topbar-title").textContent).toBe("local:owner");
  expect(paneFor("local:owner")).toEqual(owner);
  expect(workspaceStore.getState().mainPane()).toEqual(owner);
  expect(window.location.pathname).toBe("/s/local%3Aowner");
  expect(emptyStateReasons(document.body)).not.toContain("no-session");
});

function mixedChainClient() {
  const client = navClient();
  client.on("evener/navigation/read", (params) =>
    params.resource === "location" && params.ref !== undefined
      ? wireSnapshot(params, locationForRoute(params.ref, "local:owner"))
      : navigationRead(params),
  );
  return client;
}

// Back must use retained immediate-parent context even when Open ran before
// StackHost mounted. A fresh host falling through to Welcome instead of that
// parent is the bug.
test.each(["local:owner", "local:child"])(
  "responsive retained-parent walk: mixed chain from routed session %s keeps exact parents and owner",
  async (routeRef) => {
    vi.stubGlobal("innerWidth", 1280);
    const setMobile = installSwitchableViewport();
    window.history.pushState({}, "", `/s/${encodeURIComponent(routeRef)}`);
    installLocationForRoute(routeRef);
    const client = mixedChainClient();
    client.on("thread/read", ({ ref }) => {
      if (
        typeof ref !== "string" ||
        !["local:owner", "local:child", "local:grandchild", "local:great-grandchild"].includes(ref)
      ) {
        throw new Error(`Unexpected transcript ref: ${ref}`);
      }
      return { thread: { ...threadStartResponse(ref).thread, name: ref } };
    });
    const user = userEvent.setup();
    render(
      <>
        <AppShell client={client} />
        <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" label="Open child" />
        <OpenTranscriptButton transcriptRef="local:grandchild" parentRef="local:child" label="Open grandchild" />
        <OpenTranscriptButton
          transcriptRef="local:great-grandchild"
          parentRef="local:grandchild"
          label="Open great-grandchild"
        />
      </>,
    );
    await screen.findByRole("heading", { name: routeRef });
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor(routeRef)?.id));
    const owner = paneFor("local:owner");
    expect(owner).toMatchObject({ type: "session", slot: "main", params: { ref: "local:owner" } });
    expect(getDockviewApi()).not.toBeNull();
    if (routeRef === "local:owner") await user.click(screen.getByRole("button", { name: "Open child" }));
    const child = paneFor("local:child");
    expect(child).toMatchObject({
      type: "session",
      slot: "secondary",
      params: { ref: "local:child" },
    });
    await user.click(screen.getByRole("button", { name: "Open grandchild" }));
    const grandchild = paneFor("local:grandchild");
    expect(grandchild).toMatchObject({
      type: "session",
      slot: "secondary",
      params: { ref: "local:grandchild" },
    });
    await user.click(screen.getByRole("button", { name: "Open great-grandchild" }));
    const descendant = paneFor("local:great-grandchild");
    expect(descendant).toMatchObject({
      type: "session",
      slot: "secondary",
      params: { ref: "local:great-grandchild" },
    });
    expect(workspaceStore.getState().focusedPaneId).toBe(descendant?.id);
    const retained = workspaceStore.getState().panes;
    act(() => {
      vi.stubGlobal("innerWidth", 390);
      setMobile(true);
    });
    await waitFor(() => expect(screen.getByTestId("topbar-title").textContent).toBe("local:great-grandchild"));
    expect(getDockviewApi()).toBeNull();
    expect(workspaceStore.getState().focusedPaneId).toBe(descendant?.id);
    // Literal return order is independent of the production parent resolver.
    const returnTargets = [
      { target: grandchild, title: "local:grandchild" },
      { target: child, title: "local:child" },
      // A routed child carries the same recorded parent context a drilled
      // one does, so Back returns to the retained owner before Welcome.
      { target: owner, title: "local:owner" },
    ];
    for (const { target, title } of returnTargets) {
      expect(target).toBeDefined();
      await user.click(screen.getByRole("button", { name: "Back" }));
      expect(workspaceStore.getState().focusedPaneId).toBe(target?.id);
      expect(screen.getByTestId("topbar-title").textContent).toBe(title);
      expect(workspaceStore.getState().panes).toEqual(retained);
      expect(workspaceStore.getState().mainPane()).toEqual(owner);
      // The address bar names the focused conversation pane on the phone;
      // the nested location reconciles without disturbing the placement.
      expect(window.location.pathname).toBe(`/s/${encodeURIComponent(title)}`);
    }
    await user.click(screen.getByRole("button", { name: /^Sessions/ }));
    expect(screen.getByRole("dialog", { name: "Sessions" })).toBeTruthy();
    expect(workspaceStore.getState().panes).toEqual(retained);
    expect(screen.queryByRole("button", { name: "Back" })).toBeNull();
  },
);

test("Opening the conversation retains focused child after settled parent route reconciliation", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  window.history.pushState({}, "", "/s/local:owner");
  installLocationForRoute("local:owner");
  // The opened conversation pane is deep-linkable and the phone's URL sync
  // publishes its route, so the child's location must be loaded and say it
  // is nested under the owner.
  installLocationForRoute("local:child");
  const user = userEvent.setup();

  render(
    <>
      <AppShell client={navClient()} />
      <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" />
    </>,
  );
  await screen.findByText(/loading transcript/i);
  const parent = paneFor("local:owner");
  expect(parent).toMatchObject({ type: "session", slot: "main", params: { ref: "local:owner" } });
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(parent?.id));

  // userEvent's pointer interaction is wrapped in React act, so the assertion
  // below observes the AppShell workspace-panes effect, not the handler's
  // immediate pre-effect focus.
  const openButton = screen.getByRole("button", { name: "Open conversation" });
  await user.click(openButton);

  const child = workspaceStore
    .getState()
    .panes.find((pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:child");
  expect(child).toMatchObject({ type: "session", slot: "secondary" });
  expect(workspaceStore.getState().focusedPaneId).toBe(child?.id);

  await user.click(openButton);
  const repeatedChildren = workspaceStore
    .getState()
    .panes.filter((pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:child");
  expect(repeatedChildren).toHaveLength(1);
  expect(repeatedChildren[0]?.id).toBe(child?.id);
  expect(workspaceStore.getState().focusedPaneId).toBe(child?.id);
});

test("Opening the conversation retains focused child on desktop until explicit navigation takes precedence", async () => {
  window.history.pushState({}, "", "/s/local:owner");
  installLocationForRoute("local:owner");
  const user = userEvent.setup();

  render(
    <>
      <AppShell client={navClient()} />
      <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" />
    </>,
  );
  await screen.findByText(/loading transcript/i);
  const parent = paneFor("local:owner");
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(parent?.id));

  await user.click(screen.getByRole("button", { name: "Open conversation" }));
  const child = workspaceStore
    .getState()
    .panes.find((pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:child");
  expect(workspaceStore.getState().focusedPaneId).toBe(child?.id);

  act(() => {
    window.history.pushState({}, "", "/s/local:next");
    installLocationForRoute("local:next");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:next" }));
  expect(workspaceStore.getState().focusedPaneId).toBe(workspaceStore.getState().mainPane()?.id);
  expect(paneFor("local:child")).toBeUndefined();
});

test.each(["Overview", "transcript"])(
  "Forward returns to the job opened from %s after Back visits the owner",
  async (source) => {
    vi.stubGlobal("innerWidth", 390);
    installMobileViewport();
    window.history.pushState({}, "", "/s/local:owner");
    installLocationForRoute("local:owner");
    render(<AppShell client={navClient()} />);
    await screen.findByText(/loading transcript/i);
    const owner = paneFor("local:owner");
    if (source === "Overview") {
      act(() => activitySidebarStore.getState().openFor("local:owner", "jobs"));
      await screen.findByRole("button", { name: "Hide Overview" });
      act(() => openActivityJob("job:run", "local:owner"));
    } else {
      act(() => openTranscript("job:run", "local:owner"));
    }
    const log = paneFor("job:run");
    expect(log).toBeDefined();
    expect(workspaceStore.getState().focusedPaneId).toBe(log?.id);
    window.history.back();
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(owner?.id));
    window.history.forward();
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(log?.id));
    await act(async () => openAttentionSession("local:waiting"));
    expect(window.location.pathname).toBe("/s/local%3Awaiting");
    expect(window.history.state?.[OVERVIEW_HISTORY_KEY]).toBeUndefined();
    window.history.back();
    await waitFor(() => expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:owner"));
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(log?.id));
  },
);

test.each(["browser", "toolbar"])(
  "%s Back from Settings restores a removed job log before its owner",
  async (source) => {
    vi.stubGlobal("innerWidth", 390);
    installMobileViewport();
    window.history.pushState({}, "", "/s/local:owner");
    installLocationForRoute("local:owner");
    render(<AppShell client={navClient()} />);
    await screen.findByText(/loading transcript/i);
    act(() => openTranscript("job:run", "local:owner"));
    act(() => navigate("/settings"));
    await waitFor(() => expect(workspaceStore.getState().mainPane()?.type).toBe("settings"));
    if (source === "toolbar") await userEvent.setup().click(await screen.findByRole("button", { name: "Back" }));
    else window.history.back();
    await waitFor(() => expect(paneFor("job:run")).toBeDefined());
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("job:run")?.id));
    window.history.back();
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("local:owner")?.id));
  },
);

test("Back to an owner-backed job entry does not route straight through it to the session", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  window.history.pushState({}, "", "/s/local:owner");
  installLocationForRoute("local:owner");
  render(<AppShell client={navClient()} />);
  await screen.findByText(/loading transcript/i);
  const owner = paneFor("local:owner");
  await act(async () => {
    workspaceStore
      .getState()
      .openPane("transcript", { ref: "job:run", parentRef: "local:owner" }, { slot: "secondary" });
  });
  const log = paneFor("job:run");
  expect(workspaceStore.getState().focusedPaneId).toBe(log?.id);
  const pop = (state: Record<string, string>) =>
    act(async () => {
      window.history.replaceState(state, "");
      window.dispatchEvent(new PopStateEvent("popstate", { state }));
    });
  await pop({ [OVERVIEW_HISTORY_KEY]: "job:inspection" });
  expect(workspaceStore.getState().focusedPaneId).toBe(log?.id);
  await pop({});
  expect(workspaceStore.getState().focusedPaneId).toBe(owner?.id);
});

test("Opening a nested conversation's job log retains focus on the settled parent route", async () => {
  vi.stubGlobal("innerWidth", 390);
  installMobileViewport();
  window.history.pushState({}, "", "/s/local:owner");
  installLocationForRoute("local:owner");
  const user = userEvent.setup();

  render(
    <>
      <AppShell client={navClient()} />
      <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" label="Open child" />
      <OpenTranscriptButton transcriptRef="job:child-run" parentRef="local:child" label="Open job log" />
    </>,
  );
  await screen.findByText(/loading transcript/i);
  const parent = paneFor("local:owner");
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(parent?.id));

  await user.click(screen.getByRole("button", { name: "Open child" }));
  const child = workspaceStore
    .getState()
    .panes.find((pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:child");
  expect(workspaceStore.getState().focusedPaneId).toBe(child?.id);

  // The child's job log: its parent context follows the child's recorded
  // conversation parent (the routed owner), so the settled route must treat
  // the focused job log as a companion instead of refocusing the owner.
  await user.click(screen.getByRole("button", { name: "Open job log" }));
  const job = paneFor("job:child-run");
  expect(job).toMatchObject({ type: "transcript", slot: "secondary" });
  expect(workspaceStore.getState().focusedPaneId).toBe(job?.id);
  const previous = window.history.state;
  act(() => activitySidebarStore.getState().openFor("local:child", "jobs", undefined, job?.id));
  const hide = await screen.findByRole("button", { name: "Hide Overview" });
  expect(window.history.state).not.toEqual(previous);
  await user.click(hide);
  await waitFor(() => expect(window.history.state).toEqual(previous));
  expect(workspaceStore.getState().focusedPaneId).toBe(job?.id);
});

test.each(["local:owner", "local:child"])(
  "Opening the conversation retains focused grandchild on route %s with owner and immediate parent context",
  async (routeRef) => {
    vi.stubGlobal("innerWidth", 390);
    installMobileViewport();
    window.history.pushState({}, "", `/s/${routeRef}`);
    installLocationForRoute(routeRef);
    const user = userEvent.setup();
    render(
      <>
        <AppShell client={mixedChainClient()} />
        {routeRef === "local:owner" && (
          <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" label="Open child" />
        )}
        <OpenTranscriptButton transcriptRef="local:grandchild" parentRef="local:child" />
      </>,
    );
    await screen.findAllByText(/loading transcript/i);
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor(routeRef)?.id));
    const owner = workspaceStore.getState().mainPane();
    expect(owner).toMatchObject({ type: "session", params: { ref: "local:owner" } });
    if (routeRef === "local:owner") {
      await user.click(screen.getByRole("button", { name: "Open child" }));
      expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("local:child")?.id);
    }
    const parent = paneFor("local:child");
    await user.click(screen.getByRole("button", { name: "Open conversation" }));
    const grandchild = workspaceStore
      .getState()
      .panes.find((pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:grandchild");
    expect(grandchild).toBeDefined();
    expect(workspaceStore.getState().focusedPaneId).toBe(grandchild?.id);
    expect(grandchild).toMatchObject({
      slot: "secondary",
      params: { ref: "local:grandchild" },
    });
    expect(workspaceStore.getState().mainPane()).toEqual(owner);
    expect(paneFor("local:child")).toEqual(parent);
    if (routeRef === "local:owner") expect(parent?.params).toEqual({ ref: "local:child" });

    await user.click(screen.getByRole("button", { name: "Open conversation" }));
    expect(
      workspaceStore
        .getState()
        .panes.filter(
          (pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:grandchild",
        ),
    ).toEqual([grandchild]);
    expect(workspaceStore.getState().focusedPaneId).toBe(grandchild?.id);

    await user.click(screen.getByRole("button", { name: "Back" }));
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(parent?.id));
    expect(workspaceStore.getState().mainPane()).toEqual(owner);
    await user.click(screen.getByRole("button", { name: "Open conversation" }));
    expect(workspaceStore.getState().focusedPaneId).toBe(grandchild?.id);

    // An explicit new nested route wins even when it shares the same owner.
    act(() => {
      window.history.pushState({}, "", "/s/local:next-child");
      installLocationForRoute("local:next-child");
      const resource = navigationStore.getState().resources.get(keyID({ kind: "location", ref: "local:next-child" }));
      installLocation({
        ...(resource?.data as NavigationSessionLocation),
        top_level: false,
        top_level_ref: "local:owner",
      });
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("local:next-child")?.id));
    expect(workspaceStore.getState().mainPane()).toEqual(owner);
    expect(workspaceStore.getState().focusedPaneId).not.toBe(grandchild?.id);
  },
);

test.each([
  ["local:owner", "local:other-owner"],
  ["local:child", "local:other-owner"],
  ["local:child", "local:owner"],
])("settled route %s rejects an unrelated focused transcript context under %s", async (routeRef, parentRef) => {
  window.history.pushState({}, "", `/s/${routeRef}`);
  installLocationForRoute(routeRef);
  render(<AppShell client={navClient()} />);
  await screen.findAllByText(/loading transcript/i);
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor(routeRef)?.id));
  let unrelated!: string;
  act(() => {
    unrelated = workspaceStore
      .getState()
      .openPane("transcript", { ref: "local:unrelated", parentRef }, { slot: "secondary" });
    workspaceStore.getState().focusPane(unrelated);
  });
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor(routeRef)?.id));
  expect(workspaceStore.getState().focusedPaneId).not.toBe(unrelated);
  expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:owner" });
});

test.each(["local:owner", "local:child"])(
  "Open next descendant retains mixed-chain context on route %s",
  async (routeRef) => {
    vi.stubGlobal("innerWidth", 390);
    installMobileViewport();
    window.history.pushState({}, "", `/s/${routeRef}`);
    installLocationForRoute(routeRef);
    const user = userEvent.setup();
    render(
      <>
        <AppShell client={mixedChainClient()} />
        {routeRef === "local:owner" && (
          <OpenTranscriptButton transcriptRef="local:child" parentRef="local:owner" label="Open child" />
        )}
        <OpenTranscriptButton transcriptRef="local:grandchild" parentRef="local:child" />
        <OpenTranscriptButton
          transcriptRef="local:great-grandchild"
          parentRef="local:grandchild"
          label="Open next descendant"
        />
      </>,
    );
    await screen.findAllByText(/loading transcript/i);
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor(routeRef)?.id));
    if (routeRef === "local:owner") {
      await user.click(screen.getByRole("button", { name: "Open child" }));
      expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("local:child")?.id);
    }
    await user.click(screen.getByRole("button", { name: "Open conversation" }));
    const grandchild = workspaceStore
      .getState()
      .panes.find((pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:grandchild");
    expect(grandchild).toBeDefined();
    expect(workspaceStore.getState().focusedPaneId).toBe(grandchild?.id);
    const originalOwner = workspaceStore.getState().mainPane();
    expect(originalOwner).toMatchObject({ type: "session", params: { ref: "local:owner" } });
    await user.click(screen.getByRole("button", { name: "Open next descendant" }));
    const next = workspaceStore
      .getState()
      .panes.find(
        (pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:great-grandchild",
      );
    expect(next).toBeDefined();
    expect(workspaceStore.getState().focusedPaneId).toBe(next?.id);
    expect(workspaceStore.getState().mainPane()).toEqual(originalOwner);
    expect(next?.params).toEqual({ ref: "local:great-grandchild" });
    expect(paneFor("local:grandchild")).toEqual(grandchild);
    await user.click(screen.getByRole("button", { name: "Open next descendant" }));
    expect(
      workspaceStore
        .getState()
        .panes.filter(
          (pane) => pane.type === "session" && (pane.params as { ref?: unknown }).ref === "local:great-grandchild",
        ),
    ).toEqual([next]);
    expect(workspaceStore.getState().focusedPaneId).toBe(next?.id);
    await user.click(screen.getByRole("button", { name: "Back" }));
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(grandchild?.id));
    expect(workspaceStore.getState().mainPane()).toEqual(originalOwner);
  },
);

test.each(["missing", "cycle"])(
  "Open next descendant preserves the workspace when %s context cannot resolve an owner",
  async (context) => {
    window.history.pushState({}, "", "/s/local:child");
    installLocationForRoute("local:child");
    render(
      <>
        <AppShell client={navClient()} />
        <OpenTranscriptButton transcriptRef="local:next" parentRef="local:detached" />
      </>,
    );
    await screen.findAllByText(/loading transcript/i);
    await waitFor(() => expect(workspaceStore.getState().focusedPaneId).toBe(paneFor("local:child")?.id));
    const originalMain = workspaceStore.getState().mainPane();
    act(() => {
      workspaceStore
        .getState()
        .openPane("transcript", { ref: "local:detached", parentRef: "local:bridge" }, { slot: "secondary" });
      if (context === "cycle")
        workspaceStore
          .getState()
          .openPane("transcript", { ref: "local:bridge", parentRef: "local:detached" }, { slot: "secondary" });
      fireEvent.click(screen.getByRole("button", { name: "Open conversation" }));
    });
    // The detached/cyclic context has no loaded location, so the owner cannot
    // be proven. The workspace is preserved: the retained main session stays,
    // and the transcript opens beside it rather than promoting an unproven
    // parent that would discard the restored panes.
    await waitFor(() => expect(paneFor("local:next")).toBeDefined());
    expect(workspaceStore.getState().mainPane()).toEqual(originalMain);
    expect(paneFor("local:next")?.params).toEqual({ ref: "local:next" });
  },
);

// A /s/{ref} route can remain deferred until the AppWire location read says
// whether the ref is nested, and no read can resolve inside the first commit.
// StackHost fills an empty stack with welcome and publishes the focused pane's
// URL, which would overwrite the address bar with "/" during exactly that
// beat: the deep link would be gone before the location arrived, and no later
// evener/changed push could name it again.
test("mobile: a /s/{ref} deep link still opens once the tree lands, instead of being overwritten by welcome", async () => {
  navigationStore.setState({ mode: "v3" });
  installMobileViewport();

  window.history.pushState({}, "", "/s/local:s1");
  render(<AppShell client={new FakeClient("ready")} />);

  // The mobile host settles on its welcome fallback while the location is
  // still unavailable, but must preserve the deep-link URL.
  await findShellLandmark("welcome");
  expect(window.location.pathname).toBe("/s/local%3As1");

  act(() => installLocationForRoute("local:s1"));

  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:s1" }));
  // And the address bar now names it in paneToURL's own canonical form.
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3As1"));
});

test("crossing desktop → mobile → desktop preserves a focused panel and its return path", async () => {
  const setMobile = installSwitchableViewport();
  window.history.pushState({}, "", "/s/local:s1");
  installLocationForRoute("local:s1");
  const { unmount } = render(<AppShell client={new FakeClient("ready")} />);
  await screen.findByText(/loading transcript/i);
  const root = document.documentElement;
  expect.soft(root.dataset.workspaceViewport).toBe("desktop");

  let panelId!: string;
  act(() => {
    panelId = workspaceStore.getState().openPane("sessionDetails", { ref: "local:s1" }, { slot: "secondary" });
    workspaceStore.getState().focusPane(panelId);
  });
  await screen.findByRole("status", { name: "Loading session panel" });
  await waitFor(() => expect(getDockviewApi()?.panels.some((panel) => panel.id === panelId)).toBe(true));

  act(() => setMobile(true));
  expect(await screen.findByRole("status", { name: "Loading session panel" })).toBeTruthy();
  expect.soft(root.dataset.workspaceViewport).toBe("mobile");
  expect(workspaceStore.getState().focusedPaneId).toBe(panelId);
  // The scaffold header is display:none below 900px - StackHost's top-bar
  // Back is the VISIBLE mobile return path, wired to the parent session for
  // panel panes.
  expect(screen.getByRole("button", { name: "Back" })).toBeTruthy();

  act(() => {
    setMobile(false);
    // Still the mobile host, after the event but before React commits it.
    // DockRegion's shared lazy payload mounts DockHost immediately at commit.
    expect(getDockviewApi()).toBeNull();
    expect.soft(root.dataset.workspaceViewport).toBe("mobile");
  });
  await waitFor(() => expect(getDockviewApi()?.panels.some((panel) => panel.id === panelId)).toBe(true));
  expect.soft(root.dataset.workspaceViewport).toBe("desktop");
  expect(workspaceStore.getState().focusedPaneId).toBe(panelId);
  expect(getDockviewApi()).not.toBeNull();

  act(() => setMobile(true));
  await screen.findByRole("status", { name: "Loading session panel" });
  await userEvent.setup().click(screen.getByRole("button", { name: "Back" }));
  await waitFor(() => expect(workspaceStore.getState().focusedPaneId).not.toBe(panelId));
  expect(
    workspaceStore.getState().panes.find((pane) => pane.id === workspaceStore.getState().focusedPaneId)?.type,
  ).toBe("session");
  unmount();
  expect(root.dataset.workspaceViewport).toBeUndefined();
});

// --- a session tap dismisses the Sessions drawer as the tap's own intent ---

// Reopening the drawer while the session is already focused and tapping its
// row changes no focus. The drawer must still close: the tap selected a
// session, and the list is a picker, not a persistent overlay over the reader.
test("mobile: tapping the already-focused session closes the Sessions drawer", async () => {
  installMobileViewport();
  const user = userEvent.setup();
  render(<AppShell client={navClient()} />);

  // Welcome auto-opens the drawer as the phone's only way to pick a session.
  const firstDrawer = await screen.findByRole("dialog", { name: "Sessions" });
  await user.click(within(firstDrawer).getByText("Session one"));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Sessions" })).toBeNull());
  expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:s1" });

  await user.click(screen.getByRole("button", { name: "Sessions" }));
  const reopened = await screen.findByRole("dialog", { name: "Sessions" });
  await user.click(within(reopened).getByText("Session one"));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Sessions" })).toBeNull());
});

// The same tap must also dismiss the drawer and place the session while the
// route's location read is still in flight. That read is a hub round trip;
// tying both the placement and the dismissal to it makes a slow hub look like
// a dead tap and leaves the drawer covering the result.
test("mobile: a session tap places and dismisses before its location read answers", async ({ onTestFinished }) => {
  installMobileViewport();
  const ua = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSessionHeader/1");
  const height = vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(58);
  onTestFinished(() => {
    ua.mockRestore();
    height.mockRestore();
  });
  let lastHeaderRef: string | undefined;
  vi.stubGlobal("evenerEdgeToolbar", true);
  vi.stubGlobal("ReactNativeWebView", {
    postMessage: (json: string) => {
      const message = JSON.parse(json);
      if (message.type === "sessionHeader") lastHeaderRef = message.header?.sessionRef;
    },
  });
  const location = deferred<void>();
  const client = navClient();
  client.on("evener/navigation/read", (params: NavigationReadParams) => {
    if (params.resource !== "location") return navigationRead(params);
    return location.promise.then(() => navigationRead(params));
  });

  const user = userEvent.setup();
  render(<AppShell client={client} />);
  const drawer = await screen.findByRole("dialog", { name: "Sessions" });
  await user.click(within(drawer).getByText("Session one"));

  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Sessions" })).toBeNull());
  expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:s1" });

  const topBar = screen.getByTestId("topbar");
  expect(within(topBar).queryAllByRole("button")).toHaveLength(0);
  await act(async () => {
    location.resolve(undefined);
    await location.promise;
  });
  await waitFor(() => {
    expect(workspaceStore.getState().mainPane()?.params).toEqual({ ref: "local:s1" });
    expect(lastHeaderRef).toBe("local:s1");
  });
  expect(within(topBar).queryAllByRole("button")).toHaveLength(0);
});

// --- a /thread share link is not rewritten into /s ------------

// A /thread/{ref} share link is a single-pane route: isSinglePaneRoute
// (singlePane.ts) keys the chrome-stripped layout off the PATHNAME, so the
// mode survives only as long as the address bar keeps naming it. On mobile
// StackHost publishes the focused pane's URL, and a session pane serializes
// back to /s/{ref} - so the share link would be rewritten out from under the
// user the moment the routed pane takes focus, silently turning single-pane
// mode off. Desktop never rewrites it (DockHost writes no URL at all), which
// is the behaviour this pins mobile to.
test("On mobile a /thread/{ref} share link keeps its URL and its single-pane chrome", async () => {
  installMobileViewport();
  window.history.pushState({}, "", "/thread/local:s1");
  render(<AppShell client={new FakeClient("ready")} />);
  // Mobile never mounts RailHost, so there is no rail-owned navigation read;
  // the notification engine's baseline AppWire read is independent of that
  // chrome and already covers this path in production.
  await act(async () => {
    await Promise.resolve();
  });

  await waitFor(() => expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:s1" }));
  await waitFor(() => expect(window.location.pathname).toBe("/thread/local:s1"));
  expect(document.querySelector("[data-single-pane]")).not.toBeNull();
  expect(screen.queryByRole("button", { name: "Sessions" })).toBeNull();
});

// --- one boot, one baseline AppWire navigation read -------------------------

// A desktop boot has two consumers of the same navigation snapshot:
// initNotifications()'s baseline and the rail. Both must share the typed
// AppWire read seam. Publishing ready with its matching metadata must not
// trigger an extra connection event for the reconnect subscriber.
//
// The notifications engine is a module singleton already initialized by
// AppShell.tsx's own import, so a REAL boot is modelled by resetting and
// re-initializing it here - and it is deliberately left initialized
// afterwards, exactly as module evaluation leaves it for every other test in
// this file.
test("desktop boot uses the typed AppWire navigation read seam", async () => {
  const client = navClient();
  resetNotificationsForTests();
  initNotifications();
  render(<AppShell client={client} />);

  await findShellLandmark("welcome");
  await waitFor(() => expect(navigationStore.getState().resources).not.toBeNull());
  await waitFor(() => expect(connectionStore.getState().serverInfo).toBeDefined());

  // evener/command/list is the command catalog's connection-driven read
  // (stores/commandCatalog.ts): a ready client loads it without waiting for
  // a palette open.
  // thread/read and thread/unsubscribe are the background Live roster owner's
  // additive membership reads (it discovers the complete Live section), which
  // run alongside the typed navigation reads this test guards.
  expect(
    client.calls.every(
      ({ method }) =>
        method === "evener/navigation/read" ||
        method === "evener/instance/list" ||
        method === "evener/command/list" ||
        method === "thread/read" ||
        method === "thread/unsubscribe",
    ),
  ).toBe(true);
  expect(client.calls).toContainEqual({
    method: "evener/navigation/read",
    params: { resource: "manifest", representationVersion: 3 },
  });
  // Required, not just allowed above: a regression that stops loading the
  // catalog on connect must fail this test, not slip past the allow-list.
  expect(client.calls).toContainEqual({ method: "evener/command/list", params: {} });
});

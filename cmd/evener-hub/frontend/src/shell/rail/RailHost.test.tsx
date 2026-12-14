import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest as navigationManifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { act, cleanup, fireEvent, render as renderUI, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type ReactElement, useLayoutEffect } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, test, vi } from "vitest";
import { MotionProvider } from "../../motion";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { prefsStore, resetPrefsStoreForTests, SIDEBAR_WIDTH_MAX, usePrefsStore } from "../../stores/prefs";
import { activityClient } from "../../stores/sessionActivityTestUtils";
import buttonStyles from "../../widgets/button/button.module.css";
import iconButtonStyles from "../../widgets/iconbutton/iconbutton.module.css";
import { requireClass } from "../../widgets/internal/requireClass";
import { ActivitySidebar, OVERVIEW_WIDTH_PROPERTY } from "../activitybar/ActivitySidebar";
import {
  activitySidebarStore,
  resetActivitySidebarStoreForTests,
  useActivitySidebarStore,
} from "../activitybar/activitySidebarStore";
import { chromeStore, resetChromeStoreForTests } from "../chromeStore";
import { ClientProvider } from "../clientContext";
import { NavigationChromeProvider } from "../navigationChrome";
import { installFocusedScope } from "../statusbar/scopeTestUtils";
import { MOBILE_QUERY } from "../useIsMobile";
import { resetWorkspaceStoreForTests } from "../workspace";
import railStyles from "./Rail.module.css";
import { RailHost } from "./RailHost";
import { RAIL_ACTIVITY_POLL_MS } from "./railActivity";
import { revealSessionInRail, setRailRevealHandler } from "./railController";

function emptyNavResponse(needsYou = 0) {
  return {
    generation_id: "test-generation",
    revision: 1,
    sources: [],
    attentionSummary: { needsYou, error: 0, working: 0 },
    sections: { live: { count: 0 }, needs_you: { count: needsYou }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 0 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  };
}

function jsonResponse(body: unknown): Response {
  return { ok: true, status: 200, statusText: "OK", json: () => Promise.resolve(body) } as Response;
}

function render(ui: ReactElement, client = new FakeClient()) {
  return renderUI(<ClientProvider client={client}>{ui}</ClientProvider>);
}

// Commits in which a docked edge surface is closed by its store but still in
// the DOM. A reduced-motion hide has no exit to play, so it must remove the
// surface in the same commit and record nothing. A layout effect runs after the
// commit's DOM mutations, once per commit, so it sees every committed state
// even when a later commit removes the surface.
function ClosedEdgeFrames({ frames }: { frames: string[] }) {
  const railHidden = usePrefsStore((state) => state.sidebarHidden);
  const overviewOpen = useActivitySidebarStore((state) => state.open);
  useLayoutEffect(() => {
    if (railHidden && screen.queryByRole("complementary", { name: "Sessions" })) frames.push("rail");
    if (!overviewOpen && screen.queryByTestId("activity-sidebar")) frames.push("overview");
  });
  return null;
}

// motion-dom initializes its prefers-reduced-motion listener once per module
// load against window.matchMedia("(prefers-reduced-motion)"). Installing a
// MediaQueryList with real change notifications up front lets the reduced-
// motion test toggle the preference through the library's own listener.
let reducedMotionMatches = false;
const reducedMotionListeners = new Set<() => void>();

function setReducedMotionPreference(matches: boolean): void {
  reducedMotionMatches = matches;
  for (const listener of reducedMotionListeners) listener();
}

const defaultMatchMedia: typeof window.matchMedia = (media) => {
  const isReducedMotion = media === "(prefers-reduced-motion)" || media === "(prefers-reduced-motion: reduce)";
  return {
    media,
    get matches() {
      return isReducedMotion ? reducedMotionMatches : false;
    },
    onchange: null,
    addListener: () => {},
    removeListener: () => {},
    addEventListener: (_type: string, listener: EventListenerOrEventListenerObject | null) => {
      if (isReducedMotion && typeof listener === "function") reducedMotionListeners.add(listener as () => void);
    },
    removeEventListener: (_type: string, listener: EventListenerOrEventListenerObject | null) => {
      if (isReducedMotion && typeof listener === "function") reducedMotionListeners.delete(listener as () => void);
    },
    dispatchEvent: () => false,
  };
};

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
  window.matchMedia = defaultMatchMedia;
});

beforeEach(() => {
  localStorage.clear();
  resetPrefsStoreForTests();
  resetChromeStoreForTests();
  resetActivitySidebarStoreForTests();
  resetConnectionStoreForTests();
  resetNavigationStoreForTests();
  resetNavigationStoreForTests();
  navigationStore.setState({ mode: "v3" });
  resetWorkspaceStoreForTests();
  // Quiet, resolving fetch so any mounted <Rail/> refresh() doesn't throw.
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => jsonResponse(emptyNavResponse())),
  );
});

afterEach(() => {
  cleanup();
  setRailRevealHandler(null);
  setReducedMotionPreference(false);
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

// The old tri-state sidebarMode (auto/pane/rail overlay drawer) was removed
// 2026-07-24: desktop visibility is ONE persisted boolean. Docked by default;
// ☰ hides to a top-left ☰ chip (one glyph owns the toggle both ways); the
// chip (or ⌘B) docks it back.
describe("docked by default", () => {
  test("renders the full-chrome rail with a Hide sidebar affordance, no chip", () => {
    render(<RailHost />);
    expect(screen.getByTestId("rail-search")).toBeTruthy();
    expect(screen.getByRole("button", { name: /new session/i })).toBeTruthy();
    expect(screen.getByRole("button", { name: /hide sidebar/i })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /show sidebar/i })).toBeNull();
    const body = document.querySelector(`.${railStyles.body}`);
    expect(body?.className.split(/\s+/)).not.toContain(railStyles.parentScrollBody);
    expect(body?.parentElement?.className.split(/\s+/)).not.toContain(railStyles.parentScrollRail);
  });
});

describe("hide / show", () => {
  test("Hide sidebar collapses to the ☰ chip; the chip docks it back", async () => {
    const user = userEvent.setup();
    render(<RailHost />);

    await user.click(screen.getByRole("button", { name: /hide sidebar/i }));
    expect(prefsStore.getState().sidebarHidden).toBe(true);
    expect(screen.queryByTestId("rail-search")).toBeNull();

    const show = screen.getByRole("button", { name: /show sidebar/i });
    const chipBar = show.closest("[data-rail-chip]");
    expect(chipBar).toBe(show.parentElement);
    const collapsedMark = screen.getByTestId("collapsed-rail-mark");
    expect(chipBar?.contains(collapsedMark)).toBe(true);
    expect(collapsedMark.getAttribute("aria-hidden")).toBe("true");
    expect(collapsedMark.compareDocumentPosition(show) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(show.classList.contains(requireClass(buttonStyles.quiet, "button.module.css", "quiet"))).toBe(true);
    expect(show.classList.contains(requireClass(buttonStyles.secondary, "button.module.css", "secondary"))).toBe(false);
    expect(show.classList.contains(requireClass(iconButtonStyles.squareMd, "iconbutton.module.css", "squareMd"))).toBe(
      true,
    );

    await user.click(show);
    expect(prefsStore.getState().sidebarHidden).toBe(false);
    expect(screen.getByTestId("rail-search")).toBeTruthy();
  });

  test("the hidden state persists (sidebarHidden boolean round-trips localStorage)", async () => {
    const user = userEvent.setup();
    render(<RailHost />);
    await user.click(screen.getByRole("button", { name: /hide sidebar/i }));
    expect(localStorage.getItem("evener.prefs.sidebarHidden")).toBe("1");

    resetPrefsStoreForTests();
    expect(prefsStore.getState().sidebarHidden).toBe(true);
  });

  test("the chip surfaces the needs-you count in its accessible name (color-is-attention badge)", () => {
    prefsStore.getState().setSidebarHidden(true);
    navigationStore.setState({
      mode: "v3",
      manifest: {
        key: { kind: "manifest" },
        data: navigationManifest({
          sections: { live: { count: 0 }, needs_you: { count: 3 }, pin_sections: { count: 0 } },
        }),
        loadedRevision: 1,
        targetRevision: 1,
        forceToken: 0,
        etag: '"manifest"',
        loading: false,
        stale: false,
        error: null,
        generationID: "test-generation",
      },
    });
    render(<RailHost />);
    expect(screen.getByRole("button", { name: /show sidebar.*3 need attention/i })).toBeTruthy();
  });
});

test("v1 badge ignores stale legacy tree attention and uses manifest section count", () => {
  prefsStore.getState().setSidebarHidden(true);
  navigationStore.setState({
    mode: "v3",
    manifest: {
      key: { kind: "manifest" },
      data: navigationManifest({
        sections: { live: { count: 0 }, needs_you: { count: 2 }, pin_sections: { count: 0 } },
      }),
      loadedRevision: 1,
      targetRevision: 1,
      forceToken: 0,
      etag: '"manifest"',
      loading: false,
      stale: false,
      error: null,
      generationID: "generation_test",
    },
  });
  render(<RailHost />);
  expect(screen.getByRole("button", { name: /show sidebar.*2 need attention/i })).toBeTruthy();
});

describe("⌘B toggles hidden", () => {
  function pressCmdB(): boolean {
    const event = new KeyboardEvent("keydown", { key: "b", metaKey: true, bubbles: true, cancelable: true });
    act(() => {
      window.dispatchEvent(event);
    });
    return event.defaultPrevented;
  }

  test("toggles hidden -> docked -> hidden and preventDefaults the browser shortcut", () => {
    render(<RailHost />);
    expect(pressCmdB()).toBe(true);
    expect(prefsStore.getState().sidebarHidden).toBe(true);
    pressCmdB();
    expect(prefsStore.getState().sidebarHidden).toBe(false);
  });

  // Ctrl+B is the macOS emacs-style "move cursor back" binding many native
  // text fields honor - without a focus guard, this chord would hijack it
  // mid-typing (RailHost.tsx accepts meta OR ctrl for cross-platform ⌘B).
  test("Ctrl+B does not toggle when the target is a focused textarea, and does not preventDefault", () => {
    render(
      <>
        <RailHost />
        <textarea aria-label="Composer" />
      </>,
    );
    const textarea = screen.getByRole("textbox", { name: "Composer" });
    textarea.focus();
    const event = new KeyboardEvent("keydown", { key: "b", ctrlKey: true, bubbles: true, cancelable: true });
    act(() => {
      textarea.dispatchEvent(event);
    });

    expect(prefsStore.getState().sidebarHidden).toBe(false);
    expect(event.defaultPrevented).toBe(false);
  });
});

// The docked rail's width is a pref, not component state, specifically so that
// hiding/re-showing (and a reload) restores the dragged width.
describe("resizable width", () => {
  function separator(): HTMLElement {
    return screen.getByTestId("rail-resize-handle");
  }

  test("the handle reports the persisted width", () => {
    prefsStore.getState().setSidebarWidth(360);
    render(<RailHost />);
    expect(separator().getAttribute("aria-valuenow")).toBe("360");
  });

  test("a keyboard resize persists to evener.prefs.sidebarWidth and survives a remount", () => {
    const { unmount } = render(<RailHost />);
    act(() => {
      fireEvent.keyDown(separator(), { key: "End" });
    });
    expect(localStorage.getItem("evener.prefs.sidebarWidth")).toBe(String(SIDEBAR_WIDTH_MAX));

    unmount();
    resetPrefsStoreForTests(); // exactly what a reload's fresh hydration does
    render(<RailHost />);
    expect(separator().getAttribute("aria-valuenow")).toBe(String(SIDEBAR_WIDTH_MAX));
  });

  test("hiding and re-docking the sidebar restores the resized width", async () => {
    const user = userEvent.setup();
    render(<RailHost />);
    act(() => {
      fireEvent.keyDown(separator(), { key: "ArrowRight" });
    });
    const resized = separator().getAttribute("aria-valuenow");

    await user.click(screen.getByRole("button", { name: /hide sidebar/i }));
    expect(screen.queryByTestId("rail-resize-handle")).toBeNull(); // nothing to resize while hidden
    await user.click(screen.getByRole("button", { name: /show sidebar/i }));

    expect(separator().getAttribute("aria-valuenow")).toBe(resized);
  });

  // Below the mobile breakpoint the Rail fills TreeDrawer's Sheet (Rail.module.css's own
  // phone media block sets width:100%) - there is no rail edge to grab, so
  // the handle must not render at all rather than render inert.
  test("no handle in the mobile drawer", () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((media: string) => ({
        media,
        matches: media === MOBILE_QUERY,
        addEventListener: () => {},
        removeEventListener: () => {},
      })),
    );
    render(
      <NavigationChromeProvider value={vi.fn()}>
        <RailHost />
      </NavigationChromeProvider>,
    );
    expect(screen.getByTestId("rail")).toBeTruthy();
    expect(screen.queryByTestId("rail-search")).toBeNull();
    expect(screen.getByRole("searchbox")).toBeTruthy();
    expect(screen.queryByTestId("rail-resize-handle")).toBeNull();
    const body = document.querySelector(`.${railStyles.body}`);
    expect(railStyles.parentScrollBody).toBeTruthy();
    expect(body?.className.split(/\s+/)).toContain(railStyles.parentScrollBody);
  });

  test("docked tablet board outside the drawer keeps the rail as its own scroll owner", () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((media: string) => ({
        media,
        matches: media === MOBILE_QUERY,
        addEventListener: () => {},
        removeEventListener: () => {},
      })),
    );
    render(<RailHost />);
    const rail = screen.getByTestId("rail");
    const body = document.querySelector(`.${railStyles.body}`);
    expect(rail.className.split(/\s+/)).not.toContain(railStyles.parentScrollRail);
    expect(body?.className.split(/\s+/)).not.toContain(railStyles.parentScrollBody);
  });
});

describe("reveal seam (railController /project)", () => {
  test("revealing while hidden docks the rail first so the row can scroll into view", () => {
    prefsStore.getState().setSidebarHidden(true);
    render(<RailHost />);
    expect(screen.queryByTestId("rail-search")).toBeNull();

    act(() => revealSessionInRail("local:abc"));
    expect(prefsStore.getState().sidebarHidden).toBe(false);
    expect(screen.getByTestId("rail-search")).toBeTruthy();
  });

  test("clears its handler on unmount", () => {
    const { unmount } = render(<RailHost />);
    unmount();
    // No RailHost mounted: a reveal is a no-op-safe call (railController stub).
    expect(() => revealSessionInRail("local:x")).not.toThrow();
  });
});

describe("slide transition", () => {
  test("desktop rail slides in from the left edge and exits back to it without sliding on initial mount", async () => {
    const first = render(
      <MotionProvider>
        <RailHost />
      </MotionProvider>,
    );
    const initialFrame = screen.getByRole("complementary", { name: "Sessions" });
    expect(initialFrame.style.transform).not.toMatch(/translateX\(-100%\)/);
    first.unmount();

    prefsStore.getState().setSidebarHidden(true);
    render(
      <MotionProvider>
        <RailHost />
      </MotionProvider>,
    );
    expect(screen.queryByRole("complementary", { name: "Sessions" })).toBeNull();

    act(() => prefsStore.getState().setSidebarHidden(false));
    const frame = screen.getByRole("complementary", { name: "Sessions" });
    expect(frame.style.transform).toMatch(/translateX\(-100%\)/);

    act(() => prefsStore.getState().setSidebarHidden(true));
    expect(screen.getByRole("button", { name: /show sidebar/i })).toBeTruthy();
    expect(frame.isConnected).toBe(true);
    expect(frame.hasAttribute("inert")).toBe(true);
    await waitFor(() => expect(screen.queryByRole("complementary", { name: "Sessions" })).toBeNull());
  });

  test("clicking Show sidebar mid-exit interrupts the slide and keeps the rail mounted", () => {
    render(
      <MotionProvider>
        <RailHost />
      </MotionProvider>,
    );
    const frame = screen.getByRole("complementary", { name: "Sessions" });

    act(() => fireEvent.click(screen.getByRole("button", { name: /hide sidebar/i })));
    expect(prefsStore.getState().sidebarHidden).toBe(true);
    expect(frame.isConnected).toBe(true);
    expect(frame.hasAttribute("inert")).toBe(true);

    act(() => fireEvent.click(screen.getByRole("button", { name: /show sidebar/i })));
    expect(prefsStore.getState().sidebarHidden).toBe(false);
    expect(screen.getByRole("complementary", { name: "Sessions" })).toBe(frame);
    expect(frame.hasAttribute("inert")).toBe(false);
    expect(screen.queryByRole("button", { name: /show sidebar/i })).toBeNull();
  });

  test("prefers-reduced-motion swaps the desktop rail without translating from offscreen", () => {
    // motion/react emits a one-time dev warning when reduced motion is active.
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    setReducedMotionPreference(true);
    prefsStore.getState().setSidebarHidden(true);
    const closedFrames: string[] = [];
    render(
      <MotionProvider>
        <ClosedEdgeFrames frames={closedFrames} />
        <RailHost />
      </MotionProvider>,
    );

    act(() => prefsStore.getState().setSidebarHidden(false));
    const frame = screen.getByRole("complementary", { name: "Sessions" });
    expect(frame.style.transform).not.toMatch(/translateX\(-100%\)/);

    act(() => prefsStore.getState().setSidebarHidden(true));
    expect(screen.queryByRole("complementary", { name: "Sessions" })).toBeNull();
    expect(closedFrames).not.toContain("rail");
    expect(warn.mock.calls.every(([msg]) => typeof msg === "string" && msg.includes("reduced-motion-disabled"))).toBe(
      true,
    );
  });

  test("mobile rail stays unwrapped so StackHost owns its drawer/board chrome", () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((media: string) => ({
        media,
        matches: media === MOBILE_QUERY,
        addEventListener: () => {},
        removeEventListener: () => {},
      })),
    );
    render(
      <MotionProvider>
        <RailHost />
      </MotionProvider>,
    );
    expect(screen.getByTestId("rail")).toBeTruthy();
    expect(screen.queryByRole("complementary", { name: "Sessions" })).toBeNull();
  });
});

describe("transient dual-sidebar yield for Overview", () => {
  test("a working row stops sampling while Overview covers the rail and refreshes on return", async () => {
    vi.stubGlobal("innerWidth", 1000);
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    try {
      const client = activityClient();
      client.on("evener/activity/read", () => ({ sessions: [] }));
      const reads = () => client.calls.filter((call) => call.method === "evener/activity/read");
      connectionStore.getState().connect(client);
      const ref = "local:owner";
      installFocusedScope(ref);
      const manifest = navigationManifest();
      manifest.sections.live.count = 1;
      client.on("evener/navigation/read", (params) =>
        wireSnapshot(
          params,
          params.resource === "manifest" ? manifest : { sessions: [{ ref, live: true, state: "active" }] },
        ),
      );
      initNavigation(client, capability());
      await navigationStore.getState().loadSection("live", 0);
      await act(async () => {
        render(
          <>
            <RailHost />
            <ActivitySidebar />
          </>,
          client,
        );
      });
      expect(reads().map((call) => call.params)).toEqual([{ refs: [ref] }]);
      const rail = screen.getByTestId("rail");
      await act(async () => activitySidebarStore.getState().openWith("about"));
      expect(rail.closest("[inert]")).toBeTruthy();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2 * RAIL_ACTIVITY_POLL_MS);
      });
      expect(reads()).toHaveLength(1);
      await act(async () => activitySidebarStore.getState().close());
      expect(screen.getByTestId("rail")).toBe(rail);
      expect(reads()).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  test("transiently yields a 360px rail at 1024px without mutating persisted sidebarHidden, restores on close, and closes Overview on Show sidebar or ⌘B", async () => {
    const user = userEvent.setup();
    const originalInnerWidth = window.innerWidth;
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 1024 });
    try {
      setReducedMotionPreference(true);
      vi.spyOn(console, "warn").mockImplementation(() => {});
      prefsStore.getState().setSidebarWidth(360);
      expect(prefsStore.getState().sidebarHidden).toBe(false);
      expect(localStorage.getItem("evener.prefs.sidebarHidden")).toBeNull();

      const client = activityClient();
      connectionStore.getState().connect(client);
      installFocusedScope("remote:owner");
      const closedFrames: string[] = [];

      render(
        <MotionProvider>
          <ClosedEdgeFrames frames={closedFrames} />
          <RailHost />
          <ActivitySidebar />
        </MotionProvider>,
        client,
      );

      expect(screen.getByRole("complementary", { name: "Sessions" })).toBeTruthy();
      expect(chromeStore.getState().railYieldedForOverview).toBe(false);
      const railBody = document.querySelector<HTMLElement>(`.${railStyles.body}`);
      if (!railBody) throw new Error("missing rail scroll body");
      railBody.scrollTop = 240;

      // Opening Overview while focus sits inside the yielding rail (e.g. row actions menu)
      // hands focus to Hide Overview instead of leaving it inside the inert rail.
      const hideSidebarBtn = screen.getByRole("button", { name: "Hide sidebar" });
      hideSidebarBtn.focus();
      expect(document.activeElement).toBe(hideSidebarBtn);
      act(() => activitySidebarStore.getState().openWith("about"));
      const overview = await screen.findByTestId("activity-sidebar");
      expect(chromeStore.getState().railYieldedForOverview).toBe(true);
      expect(document.activeElement).toBe(within(overview).getByRole("button", { name: "Hide Overview" }));
      expect(screen.queryByRole("complementary", { name: "Sessions" })).toBeNull();
      expect(screen.getByRole("button", { name: /show sidebar/i })).toBeTruthy();
      expect(prefsStore.getState().sidebarHidden).toBe(false);
      expect(localStorage.getItem("evener.prefs.sidebarHidden")).toBeNull();
      expect(overview.style.getPropertyValue(OVERVIEW_WIDTH_PROPERTY)).toBe("320px");
      expect(railBody.isConnected).toBe(true);

      // Closing Overview clears railYieldedForOverview and restores the same 360px rail container and scrollTop.
      act(() => activitySidebarStore.getState().close());
      await waitFor(() => expect(screen.queryByTestId("activity-sidebar")).toBeNull());
      expect(closedFrames).not.toContain("overview");
      expect(chromeStore.getState().railYieldedForOverview).toBe(false);
      expect(screen.getByRole("complementary", { name: "Sessions" })).toBeTruthy();
      expect(document.querySelector(`.${railStyles.body}`)).toBe(railBody);
      expect(railBody.scrollTop).toBe(240);
      expect(screen.getByTestId("rail-resize-handle").getAttribute("aria-valuenow")).toBe("360");
      expect(localStorage.getItem("evener.prefs.sidebarHidden")).toBeNull();

      // Activating Show sidebar via keyboard while yielded closes Overview, clears
      // railYieldedForOverview, and hands focus to Hide sidebar instead of body.
      act(() => activitySidebarStore.getState().openWith("about"));
      await screen.findByTestId("activity-sidebar");
      expect(chromeStore.getState().railYieldedForOverview).toBe(true);
      const showSidebarBtn = screen.getByRole("button", { name: /show sidebar/i });
      showSidebarBtn.focus();
      expect(document.activeElement).toBe(showSidebarBtn);
      await user.keyboard("{Enter}");
      expect(activitySidebarStore.getState().open).toBe(false);
      expect(chromeStore.getState().railYieldedForOverview).toBe(false);
      const restoredHideSidebar = screen.getByRole("button", { name: "Hide sidebar" });
      expect(screen.getByRole("complementary", { name: "Sessions" })).toBeTruthy();
      expect(prefsStore.getState().sidebarHidden).toBe(false);
      expect(localStorage.getItem("evener.prefs.sidebarHidden")).toBeNull();
      await waitFor(() => expect(screen.queryByTestId("activity-sidebar")).toBeNull());
      await waitFor(() => expect(document.activeElement).toBe(restoredHideSidebar));

      // Firing ⌘B (ACTIONS.railToggle) while focus sits on Hide Overview restores focus instead of dropping to body.
      act(() => activitySidebarStore.getState().openWith("about"));
      const focusedOverview = await screen.findByTestId("activity-sidebar");
      expect(chromeStore.getState().railYieldedForOverview).toBe(true);
      const hideOverview = within(focusedOverview).getByRole("button", { name: "Hide Overview" });
      hideOverview.focus();
      expect(document.activeElement).toBe(hideOverview);
      act(() => {
        window.dispatchEvent(
          new KeyboardEvent("keydown", { key: "b", metaKey: true, bubbles: true, cancelable: true }),
        );
      });
      expect(activitySidebarStore.getState().open).toBe(false);
      expect(chromeStore.getState().railYieldedForOverview).toBe(false);
      expect(screen.getByRole("complementary", { name: "Sessions" })).toBeTruthy();
      expect(prefsStore.getState().sidebarHidden).toBe(false);
      expect(localStorage.getItem("evener.prefs.sidebarHidden")).toBeNull();
      await waitFor(() => expect(screen.queryByTestId("activity-sidebar")).toBeNull());
      await waitFor(() => {
        expect(document.activeElement).not.toBe(document.body);
        expect(document.activeElement?.closest("[inert]")).toBeNull();
      });

      // Firing ⌘B while focus is outside Overview preserves that focused control,
      // and opening Overview while focus sits outside the rail preserves that opener too.
      const externalButton = document.createElement("button");
      externalButton.textContent = "Outside";
      document.body.appendChild(externalButton);
      try {
        externalButton.focus();
        act(() => activitySidebarStore.getState().openWith("about"));
        await screen.findByTestId("activity-sidebar");
        expect(document.activeElement).toBe(externalButton);
        act(() => {
          window.dispatchEvent(
            new KeyboardEvent("keydown", { key: "b", metaKey: true, bubbles: true, cancelable: true }),
          );
        });
        await waitFor(() => expect(screen.queryByTestId("activity-sidebar")).toBeNull());
        expect(document.activeElement).toBe(externalButton);
      } finally {
        externalButton.remove();
      }
    } finally {
      Object.defineProperty(window, "innerWidth", { configurable: true, value: originalInnerWidth });
    }
  });

  test("keeps both sidebars open at 1024px with default sidebarWidth = 280 and clamps Overview to preserve the 460px center floor", async () => {
    const originalInnerWidth = window.innerWidth;
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 1024 });
    try {
      setReducedMotionPreference(true);
      vi.spyOn(console, "warn").mockImplementation(() => {});
      expect(prefsStore.getState().sidebarWidth).toBe(280);
      expect(prefsStore.getState().sidebarHidden).toBe(false);

      const client = activityClient();
      connectionStore.getState().connect(client);
      installFocusedScope("remote:owner");

      render(
        <MotionProvider>
          <RailHost />
          <ActivitySidebar />
        </MotionProvider>,
        client,
      );

      act(() => activitySidebarStore.getState().openWith("about"));
      const overview = await screen.findByTestId("activity-sidebar");
      expect(chromeStore.getState().railYieldedForOverview).toBe(false);
      expect(screen.getByRole("complementary", { name: "Sessions" })).toBeTruthy();
      expect(screen.getByTestId("overview-resize-handle").getAttribute("aria-valuemax")).toBe("284");
      expect(overview.style.getPropertyValue(OVERVIEW_WIDTH_PROPERTY)).toBe("284px");

      act(() => prefsStore.getState().setOverviewWidth(280));
      expect(overview.style.getPropertyValue(OVERVIEW_WIDTH_PROPERTY)).toBe("280px");
      expect(screen.getByRole("complementary", { name: "Sessions" })).toBeTruthy();
    } finally {
      Object.defineProperty(window, "innerWidth", { configurable: true, value: originalInnerWidth });
    }
  });
});

import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, onTestFinished, test, vi } from "vitest";
import {
  initTranscriptDisplay,
  resetTranscriptDisplayStoreForTests,
  transcriptDisplayStore,
} from "../stores/transcriptDisplay";
import {
  COMPOSER_RESTING_CHROME_QUERY,
  FINE_HOVER_POINTER_QUERY,
  hasFineHoverPointer,
  isMobileViewport,
  LANDSCAPE_PHONE_QUERY,
  MOBILE_QUERY,
  PRIMARY_TOUCH_QUERY,
  resetMobileViewportForTests,
  SHORT_HEIGHT_QUERY,
  subscribeMobileViewport,
  TABLET_QUERY,
  useCompactPhoneComposer,
  useHomeScreenEdge,
  useIsMobile,
  useWebLayout,
} from "./useIsMobile";

// jsdom answers media queries for one fixed 1024x768 window, so every test in
// this file installs a stub with the viewport it needs. FakeMediaQueryList
// mimics the modern EventTarget-shaped MediaQueryList (addEventListener/
// removeEventListener for the "change" event) - the only surface
// useIsMobile.ts itself calls - and shares one mutable `matches` value
// across every MediaQueryList a single stubbed matchMedia() call returns,
// same as a real browser: multiple callers querying the same media feature
// see the same live state and all of their own "change" listeners fire
// together on a real viewport change, not just whichever object happened
// to be queried most recently.
class FakeMediaQueryList {
  matches: boolean;
  media: string;
  private listeners = new Set<(event: MediaQueryListEvent) => void>();

  constructor(media: string, matches: boolean) {
    this.media = media;
    this.matches = matches;
  }

  addEventListener(type: string, listener: (event: MediaQueryListEvent) => void): void {
    if (type === "change") this.listeners.add(listener);
  }

  removeEventListener(type: string, listener: (event: MediaQueryListEvent) => void): void {
    if (type === "change") this.listeners.delete(listener);
  }

  // Test-only helper (not part of the real MediaQueryList API): flips
  // `matches` and notifies every listener still registered, exactly like a
  // real viewport crossing the breakpoint would.
  emit(matches: boolean): void {
    this.matches = matches;
    for (const listener of this.listeners) listener({ matches } as MediaQueryListEvent);
  }

  get listenerCount(): number {
    return this.listeners.size;
  }
}

function installMatchMediaStub(initialMatches: boolean | Record<string, boolean>) {
  const lists = new Map<string, FakeMediaQueryList>();
  const matchMedia = vi.fn((query: string) => {
    let list = lists.get(query);
    if (!list) {
      list = new FakeMediaQueryList(
        query,
        typeof initialMatches === "boolean"
          ? initialMatches && query === MOBILE_QUERY
          : (initialMatches[query] ?? false),
      );
      lists.set(query, list);
    }
    return list;
  });
  window.matchMedia = matchMedia as unknown as typeof window.matchMedia;
  return { matchMedia, lists };
}

afterEach(() => {
  cleanup();
  resetTranscriptDisplayStoreForTests();
  resetMobileViewportForTests();
  // @ts-expect-error one test's stub is never visible to the next.
  delete window.matchMedia;
});

test("returns false when the media query does not match at mount", () => {
  installMatchMediaStub(false);
  const { result } = renderHook(() => useIsMobile());
  expect(result.current).toBe(false);
});

test("returns true when the media query matches at mount", () => {
  installMatchMediaStub(true);
  const { result } = renderHook(() => useIsMobile());
  expect(result.current).toBe(true);
});

test("only Home Screen windows use the asymmetric safe area when selecting the reader and side controls", () => {
  installMatchMediaStub(false);
  const style = document.documentElement.style;
  vi.stubGlobal("innerWidth", 951);
  style.setProperty("--home-safe-right", "84px");
  const standalone = vi.spyOn(window, "navigator", "get");
  const nav = window.navigator;
  try {
    standalone.mockReturnValue(Object.create(nav, { standalone: { value: false } }));
    const safari = renderHook(() => [useIsMobile(), useHomeScreenEdge()]);
    expect(safari.result.current).toEqual([false, null]);
    safari.unmount();

    standalone.mockReturnValue(Object.create(nav, { standalone: { value: true } }));
    const resize = vi.spyOn(window, "addEventListener");
    const computed = vi.spyOn(window, "getComputedStyle");
    const installed = renderHook(() => [useIsMobile(), useHomeScreenEdge()]);
    expect(installed.result.current).toEqual([true, "right"]);
    const another = renderHook(() => useIsMobile());
    const reads = computed.mock.calls.length;
    another.rerender();
    expect(computed).toHaveBeenCalledTimes(reads);
    expect(resize.mock.calls.filter(([name]) => name === "resize")).toHaveLength(1);
    act(() => {
      style.removeProperty("--home-safe-right");
      style.setProperty("--home-safe-left", "84px");
      window.dispatchEvent(new Event("resize"));
    });
    expect(installed.result.current).toEqual([true, "left"]);
    act(() => {
      style.setProperty("--home-safe-right", "84px");
      window.dispatchEvent(new Event("resize"));
    });
    expect(installed.result.current).toEqual([true, null]);
    act(() => {
      vi.stubGlobal("innerWidth", 850);
      style.removeProperty("--home-safe-left");
      style.setProperty("--home-safe-right", "-100px");
      window.dispatchEvent(new Event("resize"));
    });
    expect(installed.result.current).toEqual([true, null]);
    vi.stubGlobal("innerWidth", 951);
    installed.unmount();
    another.unmount();
    style.removeProperty("--home-safe-left");
    style.removeProperty("--home-safe-right");
    expect(isMobileViewport()).toBe(false);
  } finally {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    style.removeProperty("--home-safe-left");
    style.removeProperty("--home-safe-right");
  }
});

test("queries with the exact <900px breakpoint string", () => {
  const { matchMedia } = installMatchMediaStub(false);
  renderHook(() => useIsMobile());
  expect(matchMedia).toHaveBeenCalledWith(MOBILE_QUERY);
});

test("updates reactively when the media query's change event fires", () => {
  const { lists } = installMatchMediaStub(false);
  const { result } = renderHook(() => useIsMobile());
  expect(result.current).toBe(false);

  act(() => {
    lists.get(MOBILE_QUERY)!.emit(true);
  });

  expect(result.current).toBe(true);
});

test("removes its change listener on unmount", () => {
  const { lists } = installMatchMediaStub(false);
  const { unmount } = renderHook(() => useIsMobile());
  const list = lists.get(MOBILE_QUERY)!;
  expect(list.listenerCount).toBe(1);

  unmount();

  expect(list.listenerCount).toBe(0);
});

test("keeps the same media-query listener across hook rerenders", () => {
  const { lists } = installMatchMediaStub(false);
  const { rerender } = renderHook(() => useIsMobile());
  const list = lists.get(MOBILE_QUERY)!;
  expect(list.listenerCount).toBe(1);
  const add = vi.spyOn(list, "addEventListener");
  const remove = vi.spyOn(list, "removeEventListener");

  rerender();
  rerender();

  expect(add).not.toHaveBeenCalled();
  expect(remove).not.toHaveBeenCalled();
  expect(list.listenerCount).toBe(1);
});

test("uses one shared live media query for direct readers and React subscribers", () => {
  const { lists, matchMedia } = installMatchMediaStub(false);
  const { result } = renderHook(() => useIsMobile());
  expect(isMobileViewport()).toBe(false);
  expect(matchMedia).toHaveBeenCalledTimes(2);
  expect(matchMedia).toHaveBeenCalledWith(MOBILE_QUERY);
  expect(matchMedia).toHaveBeenCalledWith(LANDSCAPE_PHONE_QUERY);

  act(() => lists.get(MOBILE_QUERY)!.emit(true));
  expect(result.current).toBe(true);
  expect(isMobileViewport()).toBe(true);
});

test.each([
  { direction: "mobile to desktop", initial: true, next: false, before: "mobile", after: "desktop" },
  { direction: "desktop to mobile", initial: false, next: true, before: "desktop", after: "mobile" },
] as const)(
  "publishes $direction after another hook reads the live value before its event",
  ({ initial, next, before, after }) => {
    const { lists, matchMedia } = installMatchMediaStub(initial);
    initTranscriptDisplay();
    const primary = renderHook(() => useIsMobile());
    const secondary = renderHook(() => useIsMobile());
    const firstDirectListener = vi.fn();
    const secondDirectListener = vi.fn();
    const stopFirst = subscribeMobileViewport(firstDirectListener);
    const stopSecond = subscribeMobileViewport(secondDirectListener);
    const list = lists.get(MOBILE_QUERY)!;

    expect(primary.result.current).toBe(initial);
    expect(secondary.result.current).toBe(initial);
    expect(transcriptDisplayStore.getState().viewport).toBe(before);
    expect(list.listenerCount).toBe(1);
    expect(matchMedia).toHaveBeenCalledTimes(2);

    // A MediaQueryList is live before its asynchronous change event arrives.
    // Change only that external live value, then make one existing React
    // consumer take the intervening snapshot that reproduced the browser race.
    list.matches = next;
    secondary.rerender();

    expect(secondary.result.current).toBe(next);
    expect(primary.result.current).toBe(initial);
    expect(transcriptDisplayStore.getState().viewport).toBe(before);
    expect(firstDirectListener).not.toHaveBeenCalled();
    expect(secondDirectListener).not.toHaveBeenCalled();

    act(() => list.emit(next));

    expect(primary.result.current).toBe(next);
    expect(secondary.result.current).toBe(next);
    expect(transcriptDisplayStore.getState().viewport).toBe(after);
    expect(firstDirectListener).toHaveBeenCalledTimes(1);
    expect(secondDirectListener).toHaveBeenCalledTimes(1);
    expect(list.listenerCount).toBe(1);
    expect(matchMedia).toHaveBeenCalledTimes(2);

    stopFirst();
    stopSecond();
    primary.unmount();
    secondary.unmount();
    expect(list.listenerCount).toBe(1);
    resetTranscriptDisplayStoreForTests();
    expect(list.listenerCount).toBe(0);
  },
);

test("ordinary events publish both directions once without duplicate notifications", () => {
  const { lists, matchMedia } = installMatchMediaStub(false);
  initTranscriptDisplay();
  const { result, unmount } = renderHook(() => useIsMobile());
  const directListener = vi.fn();
  const stop = subscribeMobileViewport(directListener);
  const list = lists.get(MOBILE_QUERY)!;

  act(() => list.emit(true));
  expect(result.current).toBe(true);
  expect(transcriptDisplayStore.getState().viewport).toBe("mobile");
  expect(directListener).toHaveBeenCalledTimes(1);

  expect(isMobileViewport()).toBe(true);
  expect(isMobileViewport()).toBe(true);
  act(() => list.emit(true));
  expect(directListener).toHaveBeenCalledTimes(1);

  act(() => list.emit(false));
  expect(result.current).toBe(false);
  expect(transcriptDisplayStore.getState().viewport).toBe("desktop");
  expect(directListener).toHaveBeenCalledTimes(2);
  expect(list.listenerCount).toBe(1);
  expect(matchMedia).toHaveBeenCalledTimes(2);

  stop();
  unmount();
  resetTranscriptDisplayStoreForTests();
  expect(list.listenerCount).toBe(0);
});

test("preserves a viewport change across the snapshot-to-subscribe gap", () => {
  const { lists, matchMedia } = installMatchMediaStub(false);
  expect(isMobileViewport()).toBe(false);
  const list = lists.get(MOBILE_QUERY)!;

  list.matches = true;
  const directListener = vi.fn();
  const stop = subscribeMobileViewport(directListener);
  expect(isMobileViewport()).toBe(true);

  act(() => list.emit(true));
  expect(directListener).toHaveBeenCalledTimes(1);
  expect(list.listenerCount).toBe(1);
  expect(matchMedia).toHaveBeenCalledTimes(2);

  stop();
  expect(list.listenerCount).toBe(0);
});

test("replaces the shared media source without losing existing subscribers", () => {
  const first = installMatchMediaStub(false);
  const primary = renderHook(() => useIsMobile());
  const firstList = first.lists.get(MOBILE_QUERY)!;
  expect(primary.result.current).toBe(false);
  expect(firstList.listenerCount).toBe(1);

  const replacement = installMatchMediaStub(true);
  const secondary = renderHook(() => useIsMobile());
  const replacementList = replacement.lists.get(MOBILE_QUERY)!;
  expect(firstList.listenerCount).toBe(0);
  expect(replacementList.listenerCount).toBe(1);
  expect(primary.result.current).toBe(false);
  expect(secondary.result.current).toBe(true);

  act(() => replacementList.emit(false));
  expect(primary.result.current).toBe(false);
  expect(secondary.result.current).toBe(false);
  act(() => replacementList.emit(true));
  expect(primary.result.current).toBe(true);
  expect(secondary.result.current).toBe(true);
  expect(first.matchMedia).toHaveBeenCalledTimes(2);
  expect(replacement.matchMedia).toHaveBeenCalledTimes(2);

  primary.unmount();
  secondary.unmount();
  expect(replacementList.listenerCount).toBe(0);
});

test("does not throw and returns false when window.matchMedia is unavailable", () => {
  // @ts-expect-error simulates jsdom's own honest default (no stub
  // installed at all) - the SSR-safe guard's actual target, not a
  // contrived case.
  delete window.matchMedia;
  const { result } = renderHook(() => useIsMobile());
  expect(result.current).toBe(false);
});

test("isMobileViewport directly returns false without matchMedia", () => {
  // @ts-expect-error simulates an environment without matchMedia.
  delete window.matchMedia;
  expect(isMobileViewport()).toBe(false);
});

test("isMobileViewport directly reads the current media query", () => {
  window.matchMedia = vi.fn(() => ({ matches: true })) as unknown as typeof window.matchMedia;
  expect(isMobileViewport()).toBe(true);
  expect(window.matchMedia).toHaveBeenCalledWith(MOBILE_QUERY);
});

// Mount autofocus asks whether the primary pointer can hover with fine
// precision: that capability predicts a hardware keyboard, whatever width
// the window happens to be. The width breakpoint stays its own separate
// question, so the two must read their own query.
test("hasFineHoverPointer reads the exact fine hover pointer capability query", () => {
  const { matchMedia } = installMatchMediaStub({ [FINE_HOVER_POINTER_QUERY]: true });
  expect(hasFineHoverPointer()).toBe(true);
  expect(matchMedia).toHaveBeenCalledWith(FINE_HOVER_POINTER_QUERY);
});

test.each([
  { viewport: "a narrow fine-pointer window", mobile: true, fineHover: true },
  { viewport: "a wide coarse-pointer phone", mobile: false, fineHover: false },
])("hasFineHoverPointer follows the pointer, not the width, on $viewport", ({ mobile, fineHover }) => {
  installMatchMediaStub({ [MOBILE_QUERY]: mobile, [FINE_HOVER_POINTER_QUERY]: fineHover });
  expect(isMobileViewport()).toBe(mobile);
  expect(hasFineHoverPointer()).toBe(fineHover);
});

test("hasFineHoverPointer treats a matchMedia-less environment as capable", () => {
  // @ts-expect-error simulates an environment without matchMedia.
  delete window.matchMedia;
  expect(hasFineHoverPointer()).toBe(true);
});

test("tablet layout requires both 768px width and keyboard-independent 600px height so landscape phones stay single-pane", () => {
  expect(TABLET_QUERY).toBe("(min-width: 768px)");
  expect(SHORT_HEIGHT_QUERY).toBe("(max-height: 599px)");

  // 844x390 landscape phone: MOBILE_QUERY, TABLET_QUERY, and SHORT_HEIGHT_QUERY match (height < 600px).
  installMatchMediaStub({ [MOBILE_QUERY]: true, [TABLET_QUERY]: true, [SHORT_HEIGHT_QUERY]: true });
  const phoneLandscape = renderHook(() => useWebLayout());
  expect(phoneLandscape.result.current).toBe("phone");
  phoneLandscape.unmount();

  const originalScreen = window.screen;
  try {
    // 951x669 Duo inner landscape: LANDSCAPE_PHONE_QUERY and TABLET_QUERY match, SHORT_HEIGHT_QUERY is false.
    Object.defineProperty(window, "screen", { configurable: true, value: { width: 951, height: 669 } });
    resetMobileViewportForTests();
    installMatchMediaStub({ [LANDSCAPE_PHONE_QUERY]: true, [TABLET_QUERY]: true, [SHORT_HEIGHT_QUERY]: false });
    const duoLandscape = renderHook(() => useWebLayout());
    expect(duoLandscape.result.current).toBe("tablet");
    duoLandscape.unmount();

    // 800x750 Android tablet whose virtual keyboard shrinks layout viewport height below 600px:
    // primary touch + TABLET_QUERY + keyboard-independent screen short side >= 600px stays tablet.
    Object.defineProperty(window, "screen", {
      configurable: true,
      value: { width: 800, height: 750 },
    });
    resetMobileViewportForTests();
    installMatchMediaStub({
      [MOBILE_QUERY]: true,
      [TABLET_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: true,
    });
    const androidTabletKeyboard = renderHook(() => useWebLayout());
    expect(androidTabletKeyboard.result.current).toBe("tablet");
    androidTabletKeyboard.unmount();

    // Landscape phone on iOS Safari (screen stays 390x844 even in landscape) must stay single-pane phone.
    Object.defineProperty(window, "screen", {
      configurable: true,
      value: { width: 390, height: 844 },
    });
    resetMobileViewportForTests();
    installMatchMediaStub({
      [MOBILE_QUERY]: true,
      [TABLET_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: true,
    });
    const iosLandscapePhone = renderHook(() => useWebLayout());
    expect(iosLandscapePhone.result.current).toBe("phone");
    iosLandscapePhone.unmount();
  } finally {
    Object.defineProperty(window, "screen", { configurable: true, value: originalScreen });
  }
});

test("routes LANDSCAPE_PHONE_QUERY to mobile and notifies subscribers on change", () => {
  const originalScreen = window.screen;
  onTestFinished(() => {
    Object.defineProperty(window, "screen", { configurable: true, value: originalScreen });
  });
  Object.defineProperty(window, "screen", { configurable: true, value: { width: 844, height: 390 } });
  const { lists } = installMatchMediaStub({ [MOBILE_QUERY]: false, [LANDSCAPE_PHONE_QUERY]: false });
  initTranscriptDisplay();
  const { result, unmount } = renderHook(() => useIsMobile());
  const directListener = vi.fn();
  const stop = subscribeMobileViewport(directListener);
  const landscapeList = lists.get(LANDSCAPE_PHONE_QUERY)!;

  expect(isMobileViewport()).toBe(false);
  expect(result.current).toBe(false);
  expect(transcriptDisplayStore.getState().viewport).toBe("desktop");
  expect(landscapeList.listenerCount).toBe(1);

  act(() => landscapeList.emit(true));
  expect(isMobileViewport()).toBe(true);
  expect(result.current).toBe(true);
  expect(transcriptDisplayStore.getState().viewport).toBe("mobile");
  expect(directListener).toHaveBeenCalledTimes(1);

  act(() => landscapeList.emit(false));
  expect(isMobileViewport()).toBe(false);
  expect(result.current).toBe(false);
  expect(transcriptDisplayStore.getState().viewport).toBe("desktop");
  expect(directListener).toHaveBeenCalledTimes(2);

  // A 960x740 wide touch tablet whose soft keyboard shrinks layout height <= 700px
  // (making LANDSCAPE_PHONE_QUERY match) stays on the desktop host because its
  // keyboard-independent screen short side exceeds 700px; the 951x669 Duo still
  // routes to mobile.
  Object.defineProperty(window, "screen", { configurable: true, value: { width: 960, height: 740 } });
  act(() => landscapeList.emit(true));
  expect(isMobileViewport()).toBe(false);
  expect(result.current).toBe(false);

  Object.defineProperty(window, "screen", { configurable: true, value: { width: 951, height: 669 } });
  act(() => landscapeList.emit(false));
  act(() => landscapeList.emit(true));
  expect(isMobileViewport()).toBe(true);
  expect(result.current).toBe(true);

  stop();
  unmount();
  resetTranscriptDisplayStoreForTests();
  expect(landscapeList.listenerCount).toBe(0);
});

test("useCompactPhoneComposer compacts narrow and short landscape phones while keeping Duo inner, tablet, and desktop full chrome at rest", () => {
  const originalScreen = window.screen;
  try {
    const cases: Array<{
      name: string;
      screen: { width: number; height: number };
      matches: Record<string, boolean>;
      wantCompact: boolean;
    }> = [
      {
        name: "iPhone portrait 390x844",
        screen: { width: 390, height: 844 },
        matches: { [MOBILE_QUERY]: true, [COMPOSER_RESTING_CHROME_QUERY]: false, [SHORT_HEIGHT_QUERY]: false },
        wantCompact: true,
      },
      {
        name: "Duo cover 466x678",
        screen: { width: 466, height: 678 },
        matches: { [MOBILE_QUERY]: true, [COMPOSER_RESTING_CHROME_QUERY]: false, [SHORT_HEIGHT_QUERY]: false },
        wantCompact: true,
      },
      {
        name: "iPhone landscape 844x390",
        screen: { width: 390, height: 844 },
        matches: {
          [MOBILE_QUERY]: true,
          [LANDSCAPE_PHONE_QUERY]: true,
          [COMPOSER_RESTING_CHROME_QUERY]: true,
          [PRIMARY_TOUCH_QUERY]: true,
          [SHORT_HEIGHT_QUERY]: true,
        },
        wantCompact: true,
      },
      {
        name: "Duo inner portrait 669x951",
        screen: { width: 669, height: 951 },
        matches: {
          [MOBILE_QUERY]: true,
          [COMPOSER_RESTING_CHROME_QUERY]: true,
          [PRIMARY_TOUCH_QUERY]: true,
          [SHORT_HEIGHT_QUERY]: false,
        },
        wantCompact: false,
      },
      {
        name: "Duo inner portrait 669x951 with soft keyboard shrinking viewport height",
        screen: { width: 669, height: 951 },
        matches: {
          [MOBILE_QUERY]: true,
          [COMPOSER_RESTING_CHROME_QUERY]: true,
          [PRIMARY_TOUCH_QUERY]: true,
          [SHORT_HEIGHT_QUERY]: true,
        },
        wantCompact: false,
      },
      {
        name: "Duo inner landscape 951x669",
        screen: { width: 951, height: 669 },
        matches: {
          [MOBILE_QUERY]: false,
          [LANDSCAPE_PHONE_QUERY]: true,
          [COMPOSER_RESTING_CHROME_QUERY]: true,
          [PRIMARY_TOUCH_QUERY]: true,
          [SHORT_HEIGHT_QUERY]: false,
        },
        wantCompact: false,
      },
      {
        name: "tablet portrait 768x1024",
        screen: { width: 768, height: 1024 },
        matches: {
          [MOBILE_QUERY]: true,
          [TABLET_QUERY]: true,
          [COMPOSER_RESTING_CHROME_QUERY]: true,
          [PRIMARY_TOUCH_QUERY]: true,
          [SHORT_HEIGHT_QUERY]: false,
        },
        wantCompact: false,
      },
      {
        name: "desktop 1400x900",
        screen: { width: 1400, height: 900 },
        matches: {
          [MOBILE_QUERY]: false,
          [LANDSCAPE_PHONE_QUERY]: false,
          [COMPOSER_RESTING_CHROME_QUERY]: true,
          [SHORT_HEIGHT_QUERY]: false,
        },
        wantCompact: false,
      },
    ];

    for (const c of cases) {
      Object.defineProperty(window, "screen", { configurable: true, value: c.screen });
      resetMobileViewportForTests();
      installMatchMediaStub(c.matches);
      const { result, unmount } = renderHook(() => useCompactPhoneComposer());
      expect(result.current, c.name).toBe(c.wantCompact);
      unmount();
    }
  } finally {
    Object.defineProperty(window, "screen", { configurable: true, value: originalScreen });
  }
});

test.each<{
  name: string;
  screen: { width: number; height: number };
  matches: Record<string, boolean>;
  wantCompact: boolean;
}>([
  {
    name: "iPhone portrait 390x844",
    screen: { width: 390, height: 844 },
    matches: { [MOBILE_QUERY]: true, [COMPOSER_RESTING_CHROME_QUERY]: false, [SHORT_HEIGHT_QUERY]: false },
    wantCompact: true,
  },
  {
    name: "Duo cover 466x678",
    screen: { width: 466, height: 678 },
    matches: { [MOBILE_QUERY]: true, [COMPOSER_RESTING_CHROME_QUERY]: false, [SHORT_HEIGHT_QUERY]: false },
    wantCompact: true,
  },
  {
    name: "iPhone landscape 844x390",
    screen: { width: 390, height: 844 },
    matches: {
      [MOBILE_QUERY]: true,
      [LANDSCAPE_PHONE_QUERY]: true,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: true,
    },
    wantCompact: true,
  },
  {
    name: "Duo inner portrait 669x951",
    screen: { width: 669, height: 951 },
    matches: {
      [MOBILE_QUERY]: true,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: false,
    },
    wantCompact: false,
  },
  {
    name: "Duo inner portrait 669x951 with soft keyboard shrinking viewport height",
    screen: { width: 669, height: 951 },
    matches: {
      [MOBILE_QUERY]: true,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: true,
    },
    wantCompact: false,
  },
  {
    name: "Duo inner landscape 951x669",
    screen: { width: 951, height: 669 },
    matches: {
      [MOBILE_QUERY]: false,
      [LANDSCAPE_PHONE_QUERY]: true,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: false,
    },
    wantCompact: false,
  },
  {
    name: "tablet portrait 768x1024",
    screen: { width: 768, height: 1024 },
    matches: {
      [MOBILE_QUERY]: true,
      [TABLET_QUERY]: true,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: false,
    },
    wantCompact: false,
  },
  {
    name: "desktop 1400x900",
    screen: { width: 1400, height: 900 },
    matches: {
      [MOBILE_QUERY]: false,
      [LANDSCAPE_PHONE_QUERY]: false,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: false,
    },
    wantCompact: false,
  },
])("useCompactPhoneComposer returns $wantCompact for $name", ({ name, screen, matches, wantCompact }) => {
  const originalScreen = window.screen;
  try {
    Object.defineProperty(window, "screen", { configurable: true, value: screen });
    resetMobileViewportForTests();
    installMatchMediaStub(matches);
    const { result, unmount } = renderHook(() => useCompactPhoneComposer());
    expect(result.current, name).toBe(wantCompact);
    unmount();
  } finally {
    Object.defineProperty(window, "screen", { configurable: true, value: originalScreen });
  }
});

test("useCompactPhoneComposer compacts a narrow composer container even when the viewport keeps resting chrome", () => {
  const originalScreen = window.screen;
  try {
    Object.defineProperty(window, "screen", { configurable: true, value: { width: 669, height: 951 } });
    resetMobileViewportForTests();
    installMatchMediaStub({
      [MOBILE_QUERY]: true,
      [COMPOSER_RESTING_CHROME_QUERY]: true,
      [PRIMARY_TOUCH_QUERY]: true,
      [SHORT_HEIGHT_QUERY]: false,
    });
    const narrow = renderHook(() => useCompactPhoneComposer(344));
    expect(narrow.result.current).toBe(true);
    narrow.unmount();
    const full = renderHook(() => useCompactPhoneComposer(637));
    expect(full.result.current).toBe(false);
    full.unmount();
  } finally {
    Object.defineProperty(window, "screen", { configurable: true, value: originalScreen });
  }
});

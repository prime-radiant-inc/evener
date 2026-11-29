import { useCallback, useSyncExternalStore } from "react";

export const MOBILE_QUERY = "(max-width: 899px)";
/** Viewports up to 860px tall where a full hydrated hover card can exceed
 * available height, so the non-interactive card trims secondary About rows
 * to keep title, status, and primary facts inside the viewport. */
export const SHORT_VIEWPORT_QUERY = "(max-height: 860px)";
/** Very short viewports (such as a 390px landscape phone) where even six
 * compact sections can exceed available height, so the hover card keeps only
 * title, status, context ring, and core workspace/session facts. */
export const TIGHT_VIEWPORT_QUERY = "(max-height: 560px)";
// Primary-touch landscape phones (including the Duo's 951x669pt inner display)
// route to StackHost rather than the 3-column desktop dock.
export const LANDSCAPE_PHONE_QUERY =
  "(pointer: coarse) and (hover: none) and (orientation: landscape) and (max-width: 1000px) and (max-height: 700px)";
export const PRIMARY_TOUCH_QUERY = "(pointer: coarse) and (hover: none)";
export const TABLET_WIDTH_QUERY = "(min-width: 768px)";
// StackHost already owns the mobile ceiling; the 600px height floor keeps landscape phones single-pane.
export const TABLET_QUERY = "(min-width: 768px) and (min-height: 600px)";
/** The primary pointer's capability query: fine precision and hover. */
export const FINE_HOVER_POINTER_QUERY = "(hover: hover) and (pointer: fine)";
type ViewportListener = () => void;
type MatchMediaFactory = typeof window.matchMedia;

interface MediaQuerySource {
  factory: MatchMediaFactory | null;
  list: MediaQueryList | null;
  lastNotifiedMatches: boolean;
  readonly listeners: Set<ViewportListener>;
  onChange(event: MediaQueryListEvent): void;
}

const sources = new Map<string, MediaQuerySource>();

function detachSource(source: MediaQuerySource): void {
  if (source.list !== null && typeof source.list.removeEventListener === "function")
    source.list.removeEventListener("change", source.onChange);
  source.list = null;
  source.factory = null;
}

function ensureSource(query: string): MediaQueryList | null {
  let source = sources.get(query);
  if (!source) {
    const created: MediaQuerySource = {
      factory: null,
      list: null,
      lastNotifiedMatches: false,
      listeners: new Set(),
      onChange(event) {
        if (event.matches === created.lastNotifiedMatches) return;
        created.lastNotifiedMatches = event.matches;
        for (const listener of created.listeners) listener();
      },
    };
    source = created;
    sources.set(query, source);
  }
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
    if (source.list !== null) detachSource(source);
    source.lastNotifiedMatches = false;
    return null;
  }
  if (source.list !== null && source.factory === window.matchMedia) return source.list;
  detachSource(source);
  source.factory = window.matchMedia;
  source.list = window.matchMedia(query);
  source.lastNotifiedMatches = source.list.matches;
  if (typeof source.list.addEventListener === "function") source.list.addEventListener("change", source.onChange);
  return source.list;
}

function snapshot(query: string): boolean {
  return ensureSource(query)?.matches ?? false;
}

function subscribe(query: string, listener: ViewportListener): () => void {
  ensureSource(query);
  const current = sources.get(query);
  current?.listeners.add(listener);
  return () => {
    current?.listeners.delete(listener);
    if (current?.listeners.size === 0) detachSource(current);
  };
}

/** WebKit exposes the Home Screen window separately from a Safari tab and an embedded WKWebView. */
export function isHomeScreenWindow(): boolean {
  return typeof navigator !== "undefined" && (navigator as Navigator & { standalone?: boolean }).standalone === true;
}

const homeSizeListeners = new Set<ViewportListener>();
let homeObserver: ResizeObserver | null = null;
let homeInsets: { left: number; right: number } | null = null;

function homeScreenInsets() {
  if (homeInsets) return homeInsets;
  const style = getComputedStyle(document.documentElement);
  const insets = {
    left: Number.parseFloat(style.getPropertyValue("--home-safe-left")) || 0,
    right: Number.parseFloat(style.getPropertyValue("--home-safe-right")) || 0,
  };
  if (homeSizeListeners.size) homeInsets = insets;
  return insets;
}

function workspaceViewportWidth(): number {
  if (!isHomeScreenWindow()) return window.innerWidth;
  const { left, right } = homeScreenInsets();
  return window.innerWidth - left - right;
}

function homeScreenEdge() {
  if (!isHomeScreenWindow()) return null;
  const { left, right } = homeScreenInsets();
  // One full touch target must fit on one side, outside the reading area.
  if (left >= 44 && right === 0) return "left";
  if (right >= 44 && left === 0) return "right";
  return null;
}

function onHomeScreenResize() {
  homeInsets = null;
  for (const listener of homeSizeListeners) listener();
}

function subscribeHomeScreenSize(listener: ViewportListener): () => void {
  if (!isHomeScreenWindow()) return () => {};
  if (!homeSizeListeners.size) {
    window.addEventListener("resize", onHomeScreenResize);
    if (typeof ResizeObserver !== "undefined") {
      homeObserver = new ResizeObserver(onHomeScreenResize);
      homeObserver.observe(document.documentElement);
    }
  }
  homeSizeListeners.add(listener);
  return () => {
    homeSizeListeners.delete(listener);
    if (!homeSizeListeners.size) {
      window.removeEventListener("resize", onHomeScreenResize);
      homeObserver?.disconnect();
      homeObserver = null;
      homeInsets = null;
    }
  };
}

function subscribeWorkspaceWidth(listener: ViewportListener): () => void {
  if (isHomeScreenWindow()) return subscribeHomeScreenSize(listener);
  window.addEventListener("resize", listener);
  return () => window.removeEventListener("resize", listener);
}

export function useWorkspaceViewportWidth(): number {
  return useSyncExternalStore(subscribeWorkspaceWidth, workspaceViewportWidth, () => 0);
}

export function useHomeScreenEdge(): "left" | "right" | null {
  return useSyncExternalStore(subscribeHomeScreenSize, homeScreenEdge, () => null);
}

const MOBILE_ROUTING_QUERIES = [MOBILE_QUERY, LANDSCAPE_PHONE_QUERY] as const;

function isKeyboardIndependentLandscapePhone(): boolean {
  if (!snapshot(LANDSCAPE_PHONE_QUERY)) return false;
  if (typeof window !== "undefined" && window.screen) {
    const { width, height } = window.screen;
    // A wide touch tablet (900-1000px x >700px) only matches LANDSCAPE_PHONE_QUERY
    // when interactive-widget=resizes-content shrinks the layout viewport below
    // 700px for the soft keyboard; keep it on the desktop host while preserving
    // the 951x669 Duo (short side 669 <= 700) and landscape phones (390/430).
    if (width > 0 && height > 0 && Math.min(width, height) > 700) return false;
  }
  return true;
}

/** The exact layout query shared by the shell and transcript-display state. */
export function isMobileViewport(): boolean {
  return (
    snapshot(MOBILE_QUERY) ||
    isKeyboardIndependentLandscapePhone() ||
    (isHomeScreenWindow() && workspaceViewportWidth() < 900)
  );
}

/** Whether the primary pointer hovers with fine precision, the input a pane
 * mount may safely move keyboard focus for. A missing matchMedia (jsdom, SSR)
 * counts as capable, keeping the desktop default those environments render. */
export function hasFineHoverPointer(): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return true;
  return snapshot(FINE_HOVER_POINTER_QUERY);
}

/** Subscribe to the shared mobile MediaQueryList and Home Screen inset listeners. */
export function subscribeMobileViewport(listener: ViewportListener): () => void {
  const stops = MOBILE_ROUTING_QUERIES.map((query) => subscribe(query, listener));
  const stopResize = subscribeHomeScreenSize(listener);
  return () => {
    for (const stop of stops) stop();
    stopResize();
  };
}

export function useMediaQuery(query: string): boolean {
  const onSubscribe = useCallback((listener: ViewportListener) => subscribe(query, listener), [query]);
  return useSyncExternalStore(
    onSubscribe,
    () => snapshot(query),
    () => false,
  );
}

export function useIsMobile(): boolean {
  return useSyncExternalStore(subscribeMobileViewport, isMobileViewport, () => false);
}

export type WebLayout = "phone" | "tablet" | "desktop";

function hasKeyboardIndependentTabletHeight(): boolean {
  if (typeof window === "undefined" || !window.screen) return false;
  const { width, height } = window.screen;
  return width > 0 && height > 0 && Math.min(width, height) >= 600;
}

/** Keyboard-independent height floor for primary-touch tablets under
 * interactive-widget=resizes-content (Android Chrome), where opening the soft
 * keyboard shrinks layout viewport height below 600px while screen's short side
 * stays >= 600px (landscape phones stay < 600px even on iOS). */
export function useHasTabletHeight(): boolean {
  const viewportHeight = useMediaQuery("(min-height: 600px)");
  const primaryTouch = useMediaQuery(PRIMARY_TOUCH_QUERY);
  return viewportHeight || (primaryTouch && hasKeyboardIndependentTabletHeight());
}

/** Shared tablet viewport predicate used by both StackHost and useWebLayout so
 * soft-keyboard resizes never unmount the tablet board or focused filter input. */
export function useIsTabletViewport(): boolean {
  const tabletViewport = useMediaQuery(TABLET_QUERY);
  const tabletWidth = useMediaQuery(TABLET_WIDTH_QUERY);
  const primaryTouch = useMediaQuery(PRIMARY_TOUCH_QUERY);
  return tabletViewport || (primaryTouch && tabletWidth && hasKeyboardIndependentTabletHeight());
}

export function useWebLayout(): WebLayout {
  const mobile = useIsMobile();
  const tablet = useIsTabletViewport();
  return mobile ? (tablet ? "tablet" : "phone") : "desktop";
}

// Test-only reset keeps a replaced matchMedia stub from retaining a listener.
export function resetMobileViewportForTests(): void {
  for (const source of sources.values()) {
    detachSource(source);
    source.lastNotifiedMatches = false;
    source.listeners.clear();
  }
}

// Wide workspaces keep the persisted dock preference. A narrower desktop
// uses the same rail as a transient overlay without changing that preference.
// StackHost owns the mobile drawer.
import { ACTIONS } from "@evener/appwire-client";
import { type JSX, useCallback, useEffect, useMemo, useState } from "react";
import { keybindingsRegistry } from "../../keybindings/appRegistry";
import {
  m,
  ReducedMotionPresence,
  spatialExitTransition,
  spatialTransition,
  useIsPresent,
  useReducedMotion,
} from "../../motion";
import { selectNeedsYouCount } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { clampSidebarWidth, overviewYieldsRail, prefsStore, usePrefsStore } from "../../stores/prefs";
import { Button, FocusScope, IconButton } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { activitySidebarStore } from "../activitybar/activitySidebarStore";
import { chromeStore, useChromeStore } from "../chromeStore";
import { useDesktopEdges } from "../desktopEdges";
import { EvenerMark } from "../EvenerMark";
import { installKeybindings } from "../installKeybindings";
import { NavigationChromeProvider, navigationSearchTriggers, useDismissNavigationChrome } from "../navigationChrome";
import { PaneVisibilityContext } from "../paneVisibility";
import { useIsMobile } from "../useIsMobile";
import { Rail } from "./Rail";
import styles from "./RailHost.module.css";
import { setRailRevealHandler } from "./railController";
import { SidebarIcon } from "./railIcons";

const CLASS = {
  chipBar: requireClass(styles.chipBar, "RailHost.module.css", "chipBar"),
  railFrame: requireClass(styles.railFrame, "RailHost.module.css", "railFrame"),
};

interface DesktopRailFrameProps {
  sidebarWidth: number;
  revealTarget: string | null;
  onRevealConsumed: () => void;
  drawer: { close: () => void; dismiss: () => void } | undefined;
}

// A leaving frame gives up focus immediately and releases its width as it slides. Keep the
// same presence key on a quick reversal so there is only one session tree.
function DesktopRailFrame({
  sidebarWidth,
  revealTarget,
  onRevealConsumed,
  drawer,
}: DesktopRailFrameProps): JSX.Element {
  const present = useIsPresent();
  const yielded = useChromeStore((s) => s.railYieldedForOverview) && !drawer;
  const offscreen = !present || yielded;
  const reduced = useReducedMotion();
  const enter = useMemo(spatialTransition, []);
  const leave = useMemo(spatialExitTransition, []);
  // The rail keeps its measured width. Moving its outer margin lets flex
  // place the workspace against the moving edge on every frame.
  const closed = drawer ? { x: "-100%" } : { marginLeft: -sidebarWidth };
  const opened = drawer ? { x: 0 } : { marginLeft: 0 };
  const rail = (
    <Rail
      shellBrand={!drawer}
      {...(drawer ? { onHide: drawer.close } : {})}
      width={sidebarWidth}
      {...(drawer ? {} : { onWidthChange: (width: number) => prefsStore.getState().setSidebarWidth(width) })}
      revealTarget={revealTarget}
      onRevealConsumed={onRevealConsumed}
      scrollOwner="rail"
    />
  );
  return (
    <>
      {drawer && (
        <m.div
          className={styles.backdrop}
          inert={!present || undefined}
          initial={reduced ? false : { opacity: 0 }}
          animate={{ opacity: 1 }}
          exit={reduced ? undefined : { opacity: 0, transition: leave }}
          transition={reduced ? { duration: 0 } : enter}
        >
          <Button
            variant="quiet"
            block
            style={{ height: "100%" }}
            tabIndex={-1}
            aria-label="Dismiss Sessions"
            onClick={drawer.close}
          >
            {null}
          </Button>
        </m.div>
      )}
      <m.aside
        className={drawer ? styles.overlay : CLASS.railFrame}
        data-rail-overlay={drawer && present ? "" : undefined}
        ref={(element) => {
          if (element && drawer) navigationSearchTriggers.set(element, drawer.dismiss);
        }}
        aria-label="Sessions"
        aria-hidden={offscreen || undefined}
        inert={offscreen || undefined}
        initial={reduced ? false : closed}
        animate={yielded ? closed : opened}
        exit={reduced ? undefined : { ...closed, transition: leave }}
        transition={reduced ? { duration: 0 } : yielded ? leave : enter}
      >
        <PaneVisibilityContext.Provider value={!offscreen}>
          {drawer ? (
            <FocusScope trap={present} autoFocus={false} className={styles.drawerBody}>
              <NavigationChromeProvider value={drawer.dismiss}>{rail}</NavigationChromeProvider>
            </FocusScope>
          ) : (
            rail
          )}
        </PaneVisibilityContext.Provider>
      </m.aside>
    </>
  );
}

function showDesktopSidebar(): void {
  const prefs = prefsStore.getState();
  const yielded = chromeStore.getState().railYieldedForOverview;
  const viewportWidth = typeof window === "undefined" ? undefined : window.innerWidth;
  const overviewBlocksRail =
    yielded ||
    (activitySidebarStore.getState().open && overviewYieldsRail(viewportWidth, clampSidebarWidth(prefs.sidebarWidth)));
  const activeBefore = typeof document === "undefined" ? null : document.activeElement;
  const focusWasOnShowSidebar = Boolean(
    activeBefore instanceof HTMLElement && activeBefore.matches("[data-rail-chip][data-collapsed] [data-rail-toggle]"),
  );
  const overviewEl =
    typeof document === "undefined" ? null : document.querySelector('[data-testid="activity-sidebar"]');
  const focusWasInOverview = overviewBlocksRail && Boolean(overviewEl?.contains(activeBefore));
  if (overviewBlocksRail) {
    activitySidebarStore.getState().close();
    // Clear synchronously for imperative callers like revealSessionInRail before passive effects flush.
    chromeStore.getState().setRailYieldedForOverview(false);
  }
  if (prefs.sidebarHidden) {
    prefs.setSidebarHidden(false);
  }
  if ((focusWasOnShowSidebar || focusWasInOverview) && typeof requestAnimationFrame === "function") {
    requestAnimationFrame(() => {
      const active = document.activeElement;
      if (active && active !== document.body && active.closest("[inert]") === null) return;
      const target = focusWasOnShowSidebar
        ? document.querySelector<HTMLElement>('[data-rail-toggle][aria-pressed="true"]')
        : (document.querySelector<HTMLElement>("[data-overview-toggle]") ??
          document.querySelector<HTMLElement>('[data-rail-toggle][aria-pressed="true"]'));
      target?.focus({ preventScroll: true });
    });
  }
}

export function RailHost(_props: { railSlot?: never } = {}): JSX.Element {
  const isMobile = useIsMobile();
  const inDrawer = useDismissNavigationChrome() !== null;
  const hidden = usePrefsStore((s) => s.sidebarHidden);
  const railYieldedForOverview = useChromeStore((s) => s.railYieldedForOverview);
  const { overlayRail, dockWidth } = useDesktopEdges();
  const overlay = !isMobile && overlayRail;
  const [drawerFocus, setDrawerFocus] = useState<"toggle" | "search" | null>(null);
  const drawerOpen = drawerFocus !== null;
  const effectiveHidden = overlay || hidden || railYieldedForOverview;
  const dismiss = useCallback(() => setDrawerFocus(null), []);
  const closeDrawer = useCallback(() => {
    dismiss();
    requestAnimationFrame(() =>
      document.querySelector<HTMLElement>("[data-rail-chip] [data-rail-toggle]")?.focus({ preventScroll: true }),
    );
  }, [dismiss]);
  const show = useCallback(() => {
    if (!overlay) return showDesktopSidebar();
    setDrawerFocus("search");
  }, [overlay]);
  useEffect(() => {
    if (!overlay) {
      setDrawerFocus(null);
      return;
    }
    if (!drawerFocus) return;
    // navigate() and browser Back/Forward both dispatch popstate. Keep the
    // drawer open when only the history entry's state changes.
    const openedAt = window.location.href;
    const onPopState = () => {
      if (window.location.href !== openedAt) dismiss();
    };
    window.addEventListener("popstate", onPopState);
    // The toggle shortcut is intentionally disabled in text fields.
    const target = drawerFocus === "toggle" ? "[data-rail-toggle]" : "[role=searchbox]";
    const frame = requestAnimationFrame(() =>
      document.querySelector<HTMLElement>(`[data-rail-overlay] ${target}`)?.focus({ preventScroll: true }),
    );
    const esc = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented || event.isComposing) return;
      if (document.querySelector('[role="dialog"],[role="menu"],[role="listbox"]')) return;
      event.preventDefault();
      closeDrawer();
    };
    document.addEventListener("keydown", esc);
    return () => {
      window.removeEventListener("popstate", onPopState);
      cancelAnimationFrame(frame);
      document.removeEventListener("keydown", esc);
    };
  }, [overlay, drawerFocus, closeDrawer, dismiss]);
  const sidebarWidth = usePrefsStore((s) => s.sidebarWidth);
  const navigation = useNavigationStore();
  const needsYou = selectNeedsYouCount(navigation);
  const [revealTarget, setRevealTarget] = useState<string | null>(null);
  const clearReveal = useCallback(() => setRevealTarget(null), []);

  // Desktop owns the rail. StackHost registers the same action for the mobile drawer.
  // PIN-D: ⌘B is the rail's; ⌘K (palette) is AppShell's. The chord itself is
  // the keybindings dispatcher's (keybindings/defaults.ts's rail.toggle
  // binding carries this listener's old policy verbatim: suppressed from
  // editable targets so Ctrl+B keeps its emacs "cursor back" meaning in
  // native text fields, and NO defaultPrevented check -
  // ignoreIfDefaultPrevented: false).
  useEffect(() => {
    if (isMobile) return undefined;
    installKeybindings();
    return keybindingsRegistry.getState().registerAction(ACTIONS.railToggle, () => {
      if (overlay) {
        if (drawerOpen) closeDrawer();
        else setDrawerFocus("toggle");
        return;
      }
      if (prefsStore.getState().sidebarHidden || chromeStore.getState().railYieldedForOverview) {
        showDesktopSidebar();
      } else {
        prefsStore.getState().setSidebarHidden(true);
      }
    });
  }, [isMobile, overlay, drawerOpen, closeDrawer]);

  // Reveal seam (railController /project, PIN-A). Reveal-first when hidden:
  // dock the rail so a <Rail/> is mounted to expand + scroll, then hand it
  // the ref.
  const hostHidden = !isMobile && effectiveHidden;
  useEffect(() => {
    setRailRevealHandler((ref) => {
      if (hostHidden) show();
      setRevealTarget(ref);
    });
    return () => setRailRevealHandler(null);
  }, [hostHidden, show]);

  // Width/handle/slide are the desktop docked rail's alone: mobile's Rail fills
  // TreeDrawer's sheet (where the Sheet body owns scrolling) or StackHost's
  // docked tablet board (where the rail scrolls its own session list).
  if (isMobile) {
    return (
      <Rail revealTarget={revealTarget} onRevealConsumed={clearReveal} scrollOwner={inDrawer ? "parent" : "rail"} />
    );
  }

  const label = needsYou > 0 ? `Show Sessions (${needsYou} need attention)` : "Show Sessions";
  return (
    <>
      <ReducedMotionPresence key={overlay ? "overlay" : "dock"}>
        {(overlay ? drawerOpen : !hidden) && (
          <DesktopRailFrame
            key="desktop-rail"
            sidebarWidth={overlay ? clampSidebarWidth(sidebarWidth) : dockWidth}
            revealTarget={revealTarget}
            onRevealConsumed={clearReveal}
            drawer={overlay ? { close: closeDrawer, dismiss } : undefined}
          />
        )}
      </ReducedMotionPresence>
      <div className={styles.toggleAnchor} data-rail-chip="" data-collapsed={effectiveHidden || undefined}>
        {!(overlay && drawerOpen) && (
          <div className={CLASS.chipBar}>
            <IconButton
              data-rail-toggle=""
              label={effectiveHidden ? label : "Hide Sessions"}
              title={effectiveHidden ? "Show Sessions" : "Hide Sessions"}
              icon={<SidebarIcon />}
              variant="quiet"
              size="md"
              onClick={effectiveHidden ? show : () => prefsStore.getState().setSidebarHidden(true)}
              aria-pressed={overlay ? undefined : !effectiveHidden}
              aria-expanded={overlay ? drawerOpen : undefined}
            />
            <EvenerMark testId="rail-mark" />
          </div>
        )}
      </div>
    </>
  );
}

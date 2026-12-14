// RailHost is the host AppShell mounts in place of <Rail/> at both sites (the
// desktop flex sibling and StackHost's railSlot). Desktop visibility is one
// persisted BOOLEAN — hidden or docked. There is no mode system: the old
// tri-state sidebarMode (auto/pane/rail) with its overlay-drawer "Collapsed"
// mode was removed 2026-07-24 at Jesse's direction; hiding now just removes
// the docked rail and leaves a top-left Show sidebar button that docks it
// right back. ⌘B (or Ctrl+B outside editable fields) toggles the same
// boolean; the rail header's Hide sidebar button hides it - both draw
// SidebarIcon, so one glyph owns the sidebar toggle. Mobile is untouched: StackHost's
// TreeDrawer sheet hosts the same full-chrome Rail, and the hidden pref is
// desktop-only (the drawer is mobile's own show/hide).
//
// RailHost also owns the reveal seam: the palette's /project command
// (railController) hands it a session ref; if the rail is hidden, revealing
// docks it first so there's a mounted Rail to expand + scroll.
import { ACTIONS } from "@evener/appwire-client";
import { type JSX, useCallback, useEffect, useMemo, useState } from "react";
import { keybindingsRegistry } from "../../keybindings/appRegistry";
import { m, ReducedMotionPresence, spatialExitTransition, spatialTransition, useReducedMotion } from "../../motion";
import { selectNeedsYouCount } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { clampSidebarWidth, overviewYieldsRail, prefsStore, usePrefsStore } from "../../stores/prefs";
import { IconButton } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { activitySidebarStore } from "../activitybar/activitySidebarStore";
import { chromeStore, useChromeStore } from "../chromeStore";
import { EvenerMark } from "../EvenerMark";
import { installKeybindings } from "../installKeybindings";
import { useDismissNavigationChrome } from "../navigationChrome";
import { PaneVisibilityContext } from "../paneVisibility";
import { useIsMobile } from "../useIsMobile";
import { Rail } from "./Rail";
import styles from "./RailHost.module.css";
import { setRailRevealHandler } from "./railController";
import { SidebarIcon } from "./railIcons";

const CLASS = {
  chipBar: requireClass(styles.chipBar, "RailHost.module.css", "chipBar"),
  railFrame: requireClass(styles.railFrame, "RailHost.module.css", "railFrame"),
  railFrameExiting: requireClass(styles.railFrameExiting, "RailHost.module.css", "railFrameExiting"),
};

interface DesktopRailFrameProps {
  sidebarWidth: number;
  revealTarget: string | null;
  onRevealConsumed: () => void;
  transition: ReturnType<typeof spatialTransition>;
  exitTransition: ReturnType<typeof spatialExitTransition>;
}

// With motion, presence replays the captured element while exiting; subscribing
// to sidebarHidden here marks the leaving rail inert and pointer-transparent on
// the first exit frame, and restores it immediately if reopened mid-exit.
function DesktopRailFrame({
  sidebarWidth,
  revealTarget,
  onRevealConsumed,
  transition,
  exitTransition,
}: DesktopRailFrameProps): JSX.Element {
  const hidden = usePrefsStore((s) => s.sidebarHidden);
  const yielded = useChromeStore((s) => s.railYieldedForOverview);
  const offscreen = hidden || yielded;
  const reducedMotion = useReducedMotion() === true;
  return (
    <m.aside
      className={offscreen ? `${CLASS.railFrame} ${CLASS.railFrameExiting}` : CLASS.railFrame}
      aria-label="Sessions"
      aria-hidden={yielded || undefined}
      inert={offscreen || undefined}
      // The Slide recipe: in from the left edge it lives on and back out to it,
      // by the rail's own width (docs/web-ui/motion.md, recipe 4).
      initial={reducedMotion ? false : { x: "-100%" }}
      animate={{ x: yielded ? "-100%" : 0 }}
      exit={reducedMotion ? undefined : { x: "-100%", transition: exitTransition }}
      transition={reducedMotion ? { duration: 0 } : yielded ? exitTransition : transition}
    >
      <PaneVisibilityContext.Provider value={!offscreen}>
        <Rail
          onHide={() => prefsStore.getState().setSidebarHidden(true)}
          width={sidebarWidth}
          onWidthChange={(width) => prefsStore.getState().setSidebarWidth(width)}
          revealTarget={revealTarget}
          onRevealConsumed={onRevealConsumed}
          scrollOwner="rail"
        />
      </PaneVisibilityContext.Provider>
    </m.aside>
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
    activeBefore instanceof HTMLElement && activeBefore.matches('button[aria-label^="Show sidebar"]'),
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
        ? document.querySelector<HTMLElement>('[data-sidebar-rail] [aria-label="Hide sidebar"]')
        : (document.querySelector<HTMLElement>("[data-overview-toggle]") ??
          document.querySelector<HTMLElement>('[data-sidebar-rail] [aria-label="Hide sidebar"]'));
      target?.focus({ preventScroll: true });
    });
  }
}

export function RailHost(_props: { railSlot?: never } = {}): JSX.Element {
  const isMobile = useIsMobile();
  const inDrawer = useDismissNavigationChrome() !== null;
  const hidden = usePrefsStore((s) => s.sidebarHidden);
  const railYieldedForOverview = useChromeStore((s) => s.railYieldedForOverview);
  const effectiveHidden = hidden || railYieldedForOverview;
  const sidebarWidth = usePrefsStore((s) => s.sidebarWidth);
  const navigation = useNavigationStore();
  const needsYou = selectNeedsYouCount(navigation);
  const [revealTarget, setRevealTarget] = useState<string | null>(null);
  const clearReveal = useCallback(() => setRevealTarget(null), []);
  const transition = useMemo(() => spatialTransition(), []);
  const exitTransition = useMemo(() => spatialExitTransition(), []);

  // ⌘B toggles the sidebar (desktop only — mobile's drawer is its own
  // show/hide, and with no action registered the binding is inert there).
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
      if (prefsStore.getState().sidebarHidden || chromeStore.getState().railYieldedForOverview) {
        showDesktopSidebar();
      } else {
        prefsStore.getState().setSidebarHidden(true);
      }
    });
  }, [isMobile]);

  // Reveal seam (railController /project, PIN-A). Reveal-first when hidden:
  // dock the rail so a <Rail/> is mounted to expand + scroll, then hand it
  // the ref.
  const hostHidden = !isMobile && effectiveHidden;
  useEffect(() => {
    setRailRevealHandler((ref) => {
      if (hostHidden) showDesktopSidebar();
      setRevealTarget(ref);
    });
    return () => setRailRevealHandler(null);
  }, [hostHidden]);

  // Width/handle/slide are the desktop docked rail's alone: mobile's Rail fills
  // TreeDrawer's sheet (where the Sheet body owns scrolling) or StackHost's
  // docked tablet board (where the rail scrolls its own session list).
  if (isMobile) {
    return (
      <Rail revealTarget={revealTarget} onRevealConsumed={clearReveal} scrollOwner={inDrawer ? "parent" : "rail"} />
    );
  }

  const label = needsYou > 0 ? `Show sidebar (${needsYou} need attention)` : "Show sidebar";
  return (
    <>
      <ReducedMotionPresence>
        {!hidden ? (
          <DesktopRailFrame
            key="desktop-rail"
            sidebarWidth={sidebarWidth}
            revealTarget={revealTarget}
            onRevealConsumed={clearReveal}
            transition={transition}
            exitTransition={exitTransition}
          />
        ) : null}
      </ReducedMotionPresence>
      {effectiveHidden ? (
        <div className={CLASS.chipBar} data-rail-chip="">
          <EvenerMark testId="collapsed-rail-mark" />
          <IconButton
            data-rail-toggle=""
            label={label}
            icon={<SidebarIcon />}
            variant="quiet"
            size="md"
            badge={needsYou > 0 ? { count: needsYou, tone: "attention" } : undefined}
            onClick={showDesktopSidebar}
          />
        </div>
      ) : null}
    </>
  );
}

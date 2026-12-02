// The activity sidebar: the triage surface of the zoom system. A right shell
// region (never a dockview panel, so it survives pane switches and stays out
// of the tab system) that opens from a status-bar chip or the session chrome,
// preselected to that kind's tab, and always describes the scope you're
// reading. Entrance/exit ride the spatial budget through the motion wrapper;
// reduced motion collapses them to instant layout. The kind tabs, their
// glyphs, and their counts come from the one ACTIVITY_TABS table - the same
// table the status bar's chips read, so the two surfaces cannot drift.

import {
  type CSSProperties,
  type ReactNode,
  type RefObject,
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useSyncExternalStore,
} from "react";
import { createPortal } from "react-dom";
import { m, ReducedMotionPresence, spatialExitTransition, spatialTransition } from "../../motion";
import { ActivityBodyClock } from "../../panes/session/chrome/activityTime";
import { popAgentCascade } from "../../panes/zoom/actions";
import { cascadeOrigin, cascadeOriginRef } from "../../panes/zoom/inspectionOrigin";
import { deriveCascadePath, parseZoomParams } from "../../panes/zoom/intent";
import { navigationStore, useNavigationStore } from "../../stores/navigation/store";
import {
  clampOverviewWidth,
  clampSidebarWidth,
  OVERVIEW_WIDTH_DEFAULT,
  overviewWidthMax,
  overviewWidthMin,
  overviewYieldsRail,
  usePrefsStore,
} from "../../stores/prefs";
import { useSessionActivity, useSubagentCounts } from "../../stores/sessionActivity";
import { useThreadsStore } from "../../stores/threads";
import { EntityViewsProvider, sessionEntityViews } from "../../transcriptDisplay/entityViews";
import { FocusScope, IconButton, type TabOption, Tabs } from "../../widgets";
import { DisclosurePersistenceContext } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { chromeStore } from "../chromeStore";
import { EdgeResizeHandle } from "../EdgeResizeHandle";
import { useMobileOverlayPortalHost } from "../mobileOverlayPortal";
import { OverviewIcon } from "../rail/railIcons";
import { ScopeCrumbs } from "../statusbar/ScopeCrumbs";
import { type ActivityTab, deriveScope } from "../statusbar/statusScope";
import { isMobileViewport } from "../useIsMobile";
import { useWorkspaceStore, workspaceStore } from "../workspace";
import { ActivityViewport } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import {
  activitySidebarReturnFocusTarget,
  activitySidebarStore,
  restoreActivitySidebarReturnFocus,
  scheduleActivitySidebarReturnFocus,
  useActivitySidebarScopeRef,
  useActivitySidebarStore,
} from "./activitySidebarStore";
import { ACTIVITY_TABS, activityTabSpec } from "./activityTabs";

// Custom property read by activitybar.module.css's `.sidebar`. Set inline on
// render from persisted overviewWidth and imperatively mid-drag.
export const OVERVIEW_WIDTH_PROPERTY = "--overview-width";

const CLASS = {
  sidebar: requireClass(styles.sidebar, "activitybar.module.css", "sidebar"),
  sidebarMobile: requireClass(styles.sidebarMobile, "activitybar.module.css", "sidebarMobile"),
  scope: requireClass(styles.scope, "activitybar.module.css", "scope"),
  pending: requireClass(styles.pending, "activitybar.module.css", "pending"),
  head: requireClass(styles.head, "activitybar.module.css", "head"),
  scopeBar: requireClass(styles.scopeBar, "activitybar.module.css", "scopeBar"),
  chipBar: requireClass(styles.chipBar, "activitybar.module.css", "chipBar"),
  sidebarExiting: requireClass(styles.sidebarExiting, "activitybar.module.css", "sidebarExiting"),
  body: requireClass(styles.body, "activitybar.module.css", "body"),
  focusBody: requireClass(styles.focusBody, "activitybar.module.css", "focusBody"),
  mobilePortal: requireClass(styles.mobilePortal, "activitybar.module.css", "mobilePortal"),
  mobileSurface: requireClass(styles.mobileSurface, "activitybar.module.css", "mobileSurface"),
};

// With motion, presence renders the exiting aside from the element captured
// while `open` was still true, so subscribing inside the child re-arms entry
// focus when the store closes and reopens during that exit.
function OverviewTabs({
  value,
  options,
  panelId,
  tabDomId,
  entryFocus,
}: {
  value: ActivityTab;
  options: readonly TabOption<ActivityTab>[];
  panelId: string;
  tabDomId(id: ActivityTab): string;
  entryFocus: boolean;
}) {
  const open = useActivitySidebarStore((state) => state.open);
  return (
    <Tabs<ActivityTab>
      label="Overview kind"
      value={value}
      options={options}
      onChange={(next) => activitySidebarStore.getState().setTab(next)}
      panelId={panelId}
      tabDomId={tabDomId}
      autoFocusSelected={entryFocus && open}
      focusTrigger={open}
    />
  );
}

function ActivityEdgeGutter({ edgeGutter }: { edgeGutter: ReactNode }) {
  // Hide the modal gutter on the first exit frame so StackHost's workspace
  // gutter takes over seamlessly while the reading surface slides out.
  const open = useActivitySidebarStore((state) => state.open);
  return open ? edgeGutter : null;
}

function ActivitySidebarFrame({
  mobile,
  sidebarRef,
  width,
  transition,
  exitTransition,
  edgeGutter,
  children,
}: {
  mobile: boolean;
  sidebarRef: RefObject<HTMLElement | null>;
  width: number;
  transition: ReturnType<typeof spatialTransition>;
  exitTransition: ReturnType<typeof spatialExitTransition>;
  edgeGutter?: ReactNode;
  children: ReactNode;
}) {
  // With motion, presence replays the captured element while exiting;
  // subscribing here lifts the leaving pane out of the row on its first exit
  // frame, so the Show control and the workspace settle immediately (RailHost's
  // DesktopRailFrame does the same for the rail).
  const open = useActivitySidebarStore((state) => state.open);
  const portalHost = useMobileOverlayPortalHost();
  if (mobile && edgeGutter !== undefined) {
    return createPortal(
      <FocusScope className={CLASS.mobilePortal} trap={open} autoFocus={false}>
        {/* biome-ignore lint/a11y/useAriaPropsSupportedByRole: the dialog role and aria-modal drop together only while the layer leaves, inert */}
        <aside
          ref={sidebarRef}
          inert={!open || undefined}
          data-testid="activity-sidebar"
          aria-label="Overview"
          role={open ? "dialog" : undefined}
          aria-modal={open ? true : undefined}
        >
          <div className={CLASS.mobileSurface}>
            <m.div
              className={CLASS.sidebarMobile}
              initial={{ x: "100%" }}
              animate={{ x: 0 }}
              exit={{ x: "100%", transition: exitTransition }}
              transition={transition}
            >
              <div className={CLASS.focusBody}>{children}</div>
            </m.div>
          </div>
          <ActivityEdgeGutter edgeGutter={edgeGutter} />
        </aside>
      </FocusScope>,
      portalHost ?? document.body,
    );
  }
  const exiting = !mobile && !open;
  const baseClass = mobile ? CLASS.sidebarMobile : CLASS.sidebar;
  return (
    <m.aside
      ref={sidebarRef}
      className={exiting ? `${baseClass} ${CLASS.sidebarExiting}` : baseClass}
      style={mobile ? undefined : ({ [OVERVIEW_WIDTH_PROPERTY]: `${width}px` } as CSSProperties)}
      inert={exiting || undefined}
      // The Slide recipe: in from the right edge it lives on and back out
      // to it, by the sidebar's own width.
      initial={{ x: "100%" }}
      animate={{ x: 0 }}
      exit={{ x: "100%", transition: exitTransition }}
      transition={transition}
      data-testid="activity-sidebar"
      aria-label="Overview"
      // The phone shell overlays the one stacked pane with focus trapped:
      // a modal dialog there, the non-modal Overview region on desktop.
      role={mobile ? "dialog" : undefined}
      aria-modal={mobile ? true : undefined}
    >
      <FocusScope className={CLASS.focusBody} trap={mobile} autoFocus={false}>
        {children}
      </FocusScope>
    </m.aside>
  );
}

export function ActivitySidebar({
  mobile = false,
  hasRail = true,
  edgeGutter,
  anchorRef,
  hideHeaderClose = false,
}: {
  mobile?: boolean;
  hasRail?: boolean;
  edgeGutter?: ReactNode;
  anchorRef?: RefObject<HTMLSpanElement | null>;
  hideHeaderClose?: boolean;
}) {
  const open = useActivitySidebarStore((state) => state.open);
  const tab = useActivitySidebarStore((state) => state.tab);
  const overviewWidth = usePrefsStore((state) => state.overviewWidth);
  const setOverviewWidth = usePrefsStore((state) => state.setOverviewWidth);
  const sidebarHidden = usePrefsStore((state) => state.sidebarHidden);
  const sidebarWidth = usePrefsStore((state) => state.sidebarWidth);
  const subscribeResize = useCallback(
    (onStoreChange: () => void) => {
      if (mobile || !open || typeof window === "undefined") return () => {};
      window.addEventListener("resize", onStoreChange);
      return () => window.removeEventListener("resize", onStoreChange);
    },
    [mobile, open],
  );
  const viewportWidth = useSyncExternalStore(
    subscribeResize,
    () => (typeof window === "undefined" ? undefined : window.innerWidth),
    () => undefined,
  );
  const idPrefix = useId();
  const tabPanelId = `${idPrefix}-panel`;
  const tabDomId = (id: ActivityTab) => `${idPrefix}-tab-${id}`;
  const sidebar = useRef<HTMLElement>(null);
  const showButton = useRef<HTMLButtonElement>(null);
  const hideButton = useRef<HTMLButtonElement>(null);
  const focusOnOpen = useRef(false);
  const openedFromChip = useRef(false);
  const returnToChip = useRef(false);
  // The edge Show chip unmounts as it opens the pane. Hand focus to the
  // in-pane Hide control so a keyboard or assistive-tech activation does not
  // drop to the document body. Other openers stay mounted and keep their own
  // focus behavior.
  useEffect(() => {
    if (!open) return;
    returnToChip.current = false;
    if (!focusOnOpen.current) {
      openedFromChip.current = false;
      return;
    }
    focusOnOpen.current = false;
    openedFromChip.current = true;
    hideButton.current?.focus();
  }, [open]);
  // Closing an Overview that the edge chip opened restores focus to the chip
  // after React mounts its replacement. The close handler cannot do that
  // synchronously: the chip is unmounted for the whole open state.
  useEffect(() => {
    if (open || !returnToChip.current) return;
    returnToChip.current = false;
    const chip = showButton.current;
    if (chip) chip.focus();
    else activitySidebarReturnFocusTarget(activitySidebarStore.getState().tab)?.focus();
  }, [open]);
  const returnFrame = useRef<number | null>(null);
  useEffect(
    () => () => {
      chromeStore.getState().setRailYieldedForOverview(false);
      if (returnFrame.current !== null) cancelAnimationFrame(returnFrame.current);
      // The dock is desktop-only: a teardown that lands in the phone host ends
      // the inspection rather than reopening it as the phone's blocking Overview.
      if (!mobile && isMobileViewport()) activitySidebarStore.getState().close();
    },
    [mobile],
  );
  const close = useCallback(() => {
    const focusInside = sidebar.current?.contains(document.activeElement);
    const returnToEdgeChip = focusInside && openedFromChip.current;
    activitySidebarStore.getState().close();
    if (!focusInside) return;
    if (returnToEdgeChip) {
      returnToChip.current = true;
      return;
    }
    // The phone shell must reveal its underlying pane before selecting a
    // visible return control. A newer opening keeps ownership of focus.
    if (mobile) scheduleActivitySidebarReturnFocus(returnFrame);
    else {
      if (returnFrame.current !== null) {
        cancelAnimationFrame(returnFrame.current);
        returnFrame.current = null;
      }
      restoreActivitySidebarReturnFocus();
    }
  }, [mobile]);
  // Narrow subscriptions: re-render on the resources map (nav data) or the
  // scope's ref, not on every store touch.
  const resources = useNavigationStore((state) => state.resources);
  const ref = useActivitySidebarScopeRef();
  const focusedPane = useWorkspaceStore((state) => state.panes.find((pane) => pane.id === state.focusedPaneId));
  useEffect(() => {
    if (open && ref !== null) activitySidebarStore.getState().retainOpenView(ref);
  }, [open, ref]);
  const { snapshot } = useSessionActivity(open ? ref : null);
  // The watch detail resolves entity names from the evidence the session
  // transcript beside this surface already loaded. Only the Watches tab
  // mounts that detail; without a provider here the live route fell back to
  // raw ids.
  const entities = useMemo(
    () => (open && tab === "watches" && ref !== null ? sessionEntityViews({ sessionRef: ref, snapshot }) : undefined),
    [open, tab, ref, snapshot],
  );
  const subagents = useSubagentCounts(open ? ref : null);
  const linksCount = useThreadsStore((state) =>
    open && ref !== null ? (state.threads.get(ref)?.sessionUrls.length ?? null) : null,
  );
  // Closed derives nothing: the sidebar is mounted for the whole desktop
  // session, and a location lookup plus recursive walk per polling update
  // duplicates the StatusBar's own derivation for a surface nothing shows.
  // biome-ignore lint/correctness/useExhaustiveDependencies: `resources` is the memo's invalidation key, not a value the memo reads (the store is read imperatively inside)
  const scope = useMemo(() => {
    if (!open || ref === null) return null;
    const derived = deriveScope(navigationStore.getState(), ref, snapshot, subagents, linksCount);
    if (focusedPane?.type !== "sessionZoom" || !derived.ancestryKnown) return derived;
    const params = parseZoomParams(focusedPane.params);
    if (!params) return derived;
    // The crumb rebase covers any held column of the focused cascade, not only
    // its leaf: an embedded conversation's Overview holds a parent column, so
    // that scope keeps its own ancestry while each crumb is rebound to the
    // cascade's requested ref for the column it names. The leaf's proven
    // activity context describes the full path; a held parent is only covered
    // by the cascade's recorded edge suffix, which begins at the cascade's own
    // source, so the suffix is aligned to the held scope's own last crumb
    // (deriveScope appends it) before rebasing: everything above the chain's
    // start keeps its authoritative ref.
    const leaf = params.ref === ref;
    const scopes = deriveCascadePath(params, leaf ? (snapshot?.context ?? null) : null).scopes;
    const held = scopes.findIndex((scope) => scope.requestedRef === ref);
    if (held < 0) return derived;
    const offset = derived.path.length - 1 - held;
    if (offset < 0) return derived;
    const originRef = cascadeOriginRef(focusedPane);
    const path = derived.path.map((crumb, index) =>
      index < offset ? crumb : { ...crumb, ref: scopes[index - offset]?.requestedRef ?? crumb.ref },
    );
    // The origin conversation never renders in the cascade, so the leaf's
    // breadcrumb cannot offer it: the rendered scopes are the clickable path.
    // A held parent column keeps its whole ancestry, whose origin crumb routes
    // to the retained origin pane instead.
    return { ...derived, path: leaf ? path.filter((crumb) => crumb.ref !== originRef) : path };
  }, [open, resources, ref, snapshot, subagents, linksCount, focusedPane]);
  const desktopVisible = !mobile && open && scope !== null;
  const minWidth = desktopVisible ? overviewWidthMin() : OVERVIEW_WIDTH_DEFAULT;
  const desiredRailWidth = desktopVisible && hasRail && !sidebarHidden ? clampSidebarWidth(sidebarWidth) : 0;
  const shouldYieldRail = overviewYieldsRail(viewportWidth, desiredRailWidth, minWidth);
  const activeRailWidth = shouldYieldRail ? 0 : desiredRailWidth;
  const maxWidth = desktopVisible ? overviewWidthMax(viewportWidth, minWidth, activeRailWidth) : OVERVIEW_WIDTH_DEFAULT;
  const displayWidth = desktopVisible
    ? clampOverviewWidth(overviewWidth, viewportWidth, minWidth, activeRailWidth)
    : OVERVIEW_WIDTH_DEFAULT;
  useEffect(() => {
    const active = typeof document === "undefined" ? null : document.activeElement;
    const focusInYieldingRail =
      shouldYieldRail && active instanceof HTMLElement && active.closest("[data-sidebar-rail]") !== null;
    chromeStore.getState().setRailYieldedForOverview(shouldYieldRail);
    if (focusInYieldingRail) {
      hideButton.current?.focus();
    }
  }, [shouldYieldRail]);
  const Body = scope === null ? null : activityTabSpec(tab).Body;
  const tabOptions =
    scope === null
      ? []
      : ACTIVITY_TABS.map((spec) => ({
          value: spec.id,
          label: spec.label,
          detail: spec.tabDetail?.(scope.counts),
          accessibleLabel: spec.chipLabel(scope.counts),
        }));
  // Resolved once per mount: spatialTransition reads getComputedStyle (a
  // style pass), and the token changes with the theme at most, so paying
  // that read on every render taxes each scope change for nothing.
  const transition = useMemo(() => spatialTransition(), []);
  const exitTransition = useMemo(() => spatialExitTransition(), []);

  // Esc closes the sidebar while it's open - the dismiss gesture every
  // transient surface in this app honors. defaultPrevented means something
  // already claimed it, so the sidebar stands. Attached to WINDOW, not
  // document: the app's keybinding dispatcher attaches to window at boot
  // (installKeybindings), before any sidebar can open, and window listeners
  // run in attach order - so a scope-bound Esc (Settings' close chord,
  // SelectionQuote) is claimed and preventDefaulted before this listener
  // ever sees it, and one Esc never dismisses two surfaces.
  useEffect(() => {
    if (!open) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !event.defaultPrevented) close();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, close]);
  const hideControl =
    open && scope !== null && !hideHeaderClose ? (
      <IconButton
        ref={hideButton}
        label="Hide Overview"
        icon={<OverviewIcon />}
        variant="quiet"
        size={mobile ? "sm" : "md"}
        onClick={close}
      />
    ) : null;
  const scopeContent =
    open && scope !== null ? (
      <div className={CLASS.scope}>
        <ScopeCrumbs
          path={scope.path}
          hierarchy
          onNavigate={
            focusedPane?.type === "sessionZoom"
              ? (ancestor) => {
                  // The origin conversation never renders inside a
                  // separated inspector's cascade, and selecting it
                  // there is refused: its crumb routes to the
                  // retained origin pane instead of doing nothing.
                  const origin = cascadeOriginRef(focusedPane) === ancestor ? cascadeOrigin(focusedPane) : null;
                  if (origin) {
                    workspaceStore.getState().focusPane(origin.id);
                    return;
                  }
                  popAgentCascade(focusedPane.id, ancestor);
                }
              : undefined
          }
        />
        {!scope.ancestryKnown ? <span className={CLASS.pending}>Finding session context…</span> : null}
      </div>
    ) : null;
  return (
    <>
      <ReducedMotionPresence>
        {open && scope !== null ? (
          <ActivitySidebarFrame
            mobile={mobile}
            sidebarRef={sidebar}
            width={displayWidth}
            transition={transition}
            exitTransition={exitTransition}
            edgeGutter={edgeGutter}
          >
            {anchorRef ? <span ref={anchorRef} hidden /> : null}
            {!mobile ? (
              <>
                <div className={CLASS.head}>{hideControl}</div>
                <div className={CLASS.scopeBar}>{scopeContent}</div>
              </>
            ) : (
              <div className={CLASS.head}>
                {scopeContent}
                {hideControl}
              </div>
            )}
            <OverviewTabs
              key={scope.leaf.ref}
              value={tab}
              options={tabOptions}
              panelId={tabPanelId}
              tabDomId={tabDomId}
              entryFocus={mobile}
            />
            <DisclosurePersistenceContext.Provider value={JSON.stringify([scope.leaf.ref, tab])}>
              <ActivityBodyClock>
                {(now) => (
                  <EntityViewsProvider entities={entities} ownerRef={ref ?? undefined}>
                    <ActivityViewport
                      key={JSON.stringify([scope.leaf.ref, tab])}
                      sessionRef={scope.leaf.ref}
                      tab={tab}
                      className={CLASS.body}
                      panel={{ id: tabPanelId, labelledBy: tabDomId(tab) }}
                    >
                      {Body === null ? null : <Body scope={scope} now={now} />}
                    </ActivityViewport>
                  </EntityViewsProvider>
                )}
              </ActivityBodyClock>
            </DisclosurePersistenceContext.Provider>
            {!mobile ? (
              <EdgeResizeHandle
                edge="left"
                width={displayWidth}
                minWidth={minWidth}
                maxWidth={maxWidth}
                defaultWidth={OVERVIEW_WIDTH_DEFAULT}
                cssProperty={OVERVIEW_WIDTH_PROPERTY}
                label="Resize Overview"
                testId="overview-resize-handle"
                onCommit={setOverviewWidth}
                targetRef={sidebar}
              />
            ) : null}
          </ActivitySidebarFrame>
        ) : null}
      </ReducedMotionPresence>
      {!mobile && !open && ref !== null ? (
        <div className={CLASS.chipBar} data-overview-chip="">
          <IconButton
            ref={showButton}
            data-overview-toggle=""
            label="Show Overview"
            icon={<OverviewIcon />}
            variant="quiet"
            size="md"
            onClick={() => {
              focusOnOpen.current = true;
              activitySidebarStore.getState().toggle();
            }}
          />
        </div>
      ) : null}
    </>
  );
}

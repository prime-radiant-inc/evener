// The activity sidebar: the triage surface of the zoom system. A right shell
// region (never a dockview panel, so it survives pane switches and stays out
// of the tab system) that opens from a status-bar chip or the session chrome,
// preselected to that kind's tab, and always describes the scope you're
// reading. Entrance/exit ride the spatial budget through the motion wrapper;
// reduced motion collapses them to instant layout. The kind tabs, their
// glyphs, and their counts come from the one ACTIVITY_TABS table - the same
// table the status bar's chips read, so the two surfaces cannot drift.

import { Info, Link2, ListChecks, Radio, SquareTerminal, Users, X } from "lucide-react";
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
import { canUseAgentShortcut } from "../../keybindings/dispatcher";
import { m, ReducedMotionPresence, spatialExitTransition, spatialTransition } from "../../motion";
import { ActivityBodyClock } from "../../panes/session/chrome/activityTime";
import { popAgentCascade } from "../../panes/zoom/actions";
import { focusAgentColumn } from "../../panes/zoom/agentName";
import { hasRenderedColumn, zoomPaneCoversConversation } from "../../panes/zoom/cascadeCoverage";
import { cascadeOrigin, cascadeOriginRef } from "../../panes/zoom/inspectionOrigin";
import { deriveCascadePath, parseZoomParams } from "../../panes/zoom/intent";
import { navigationStore, useNavigationStore } from "../../stores/navigation/store";
import {
  clampOverviewWidth,
  OVERVIEW_WIDTH_DEFAULT,
  overviewWidthMax,
  overviewWidthMin,
  overviewYieldsRail,
  usePrefsStore,
} from "../../stores/prefs";
import { useSessionActivity, useSubagentCounts } from "../../stores/sessionActivity";
import { useThreadsStore } from "../../stores/threads";
import { EntityViewsProvider, sessionEntityViews } from "../../transcriptDisplay/entityViews";
import { Button, FocusScope, IconButton } from "../../widgets";
import { DisclosurePersistenceContext } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { chromeStore } from "../chromeStore";
import { SPLIT_READING_WIDTH, useDesktopEdges } from "../desktopEdges";
import { EdgeResizeHandle } from "../EdgeResizeHandle";
import { useMobileOverlayPortalHost } from "../mobileOverlayPortal";
import { openSessionByRef } from "../sessionPlacement";
import { ScopeCrumbs } from "../statusbar/ScopeCrumbs";
import { deriveScope, type ScopeCounts } from "../statusbar/statusScope";
import { useActivityTasks } from "../statusbar/useActivityScope";
import { isMobileViewport } from "../useIsMobile";
import { useWorkspaceStore, workspaceStore } from "../workspace";
import { ActivityViewport } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import {
  activitySidebarStore,
  restoreActivitySidebarReturnFocus,
  scheduleActivitySidebarReturnFocus,
  useActivitySidebarScopeRef,
  useActivitySidebarStore,
} from "./activitySidebarStore";
import { ACTIVITY_TABS, activityTabSpec } from "./activityTabs";
import phoneStyles from "./phoneOverview.module.css";
import { useMobileOverviewBack } from "./useMobileOverviewBack";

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
  sidebarExiting: requireClass(styles.sidebarExiting, "activitybar.module.css", "sidebarExiting"),
  body: requireClass(styles.body, "activitybar.module.css", "body"),
  focusBody: requireClass(styles.focusBody, "activitybar.module.css", "focusBody"),
  mobilePortal: requireClass(styles.mobilePortal, "activitybar.module.css", "mobilePortal"),
  mobileSurface: requireClass(styles.mobileSurface, "activitybar.module.css", "mobileSurface"),
};

const sectionIcons = {
  about: Info,
  links: Link2,
  agents: Users,
  jobs: SquareTerminal,
  watches: Radio,
  tasks: ListChecks,
};
function ActivityEdgeGutter({ edgeGutter }: { edgeGutter: ReactNode }) {
  // Hide the modal gutter on the first exit frame so StackHost's workspace
  // gutter takes over seamlessly while the reading surface slides out.
  const open = useActivitySidebarStore((state) => state.open);
  return open ? edgeGutter : null;
}

function ActivitySidebarFrame({
  overlay,
  mobile,
  sidebarRef,
  width,
  transition,
  exitTransition,
  edgeGutter,
  children,
}: {
  overlay: boolean;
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
      data-overview-overlay={overlay || undefined}
      aria-label="Overview"
      // The phone shell overlays the one stacked pane with focus trapped:
      // a modal dialog there, the non-modal Overview region on desktop.
      role={mobile ? "dialog" : undefined}
      aria-modal={mobile ? true : undefined}
    >
      <FocusScope className={CLASS.focusBody} trap={mobile || overlay} autoFocus={false}>
        {children}
      </FocusScope>
    </m.aside>
  );
}

function agentTreeTarget(panel: HTMLElement | null) {
  const tree = panel?.querySelector("[data-agent-tree]");
  return (
    tree?.querySelector<HTMLButtonElement>("button[aria-current]") ?? tree?.querySelector<HTMLButtonElement>("button")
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
  const panel = `${idPrefix}-panel`;
  const title = `${idPrefix}-tab-${tab}`;
  const strip = useRef<HTMLDivElement>(null);
  const sidebar = useRef<HTMLElement>(null);
  const hideButton = useRef<HTMLButtonElement>(null);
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
    activitySidebarStore.getState().close();
    if (!focusInside) return;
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
  const inspectedRef = useActivitySidebarScopeRef();
  // The tree is a navigator for the whole cascade, including siblings of
  // the current column. Other tabs still inspect the requested conversation.
  const cascade = useWorkspaceStore((s) => {
    if (mobile || !inspectedRef) return undefined;
    const candidates = s.panes.filter(
      (p) =>
        p.type === "sessionZoom" &&
        (cascadeOriginRef(p) === inspectedRef || zoomPaneCoversConversation(p, inspectedRef)),
    );
    return (
      candidates.find((p) => p.id === s.focusedPaneId) ??
      candidates.find((p) => p.slot === "secondary") ??
      candidates[0]
    );
  });
  // Inspect a single owner even when the Agents tab lists its entire family.
  // A deep-linked agent may have no cascade pane: prefer its proven activity
  // context and use the retained origin until the context arrives.
  const ref = inspectedRef;
  const { snapshot } = useSessionActivity(open ? ref : null);
  const context = snapshot?.context;
  const rootRef =
    context?.parentRef && context.rootRef !== context.ref
      ? context.rootRef
      : cascade
        ? (cascadeOriginRef(cascade) ?? parseZoomParams(cascade.params)?.source.params.ref)
        : null;
  const treeRef = rootRef && rootRef !== ref ? rootRef : null;
  const currentAgent = treeRef ? (context?.ref ?? ref) : null;
  const { snapshot: treeSnapshot } = useSessionActivity(open && tab === "agents" ? treeRef : null);
  const mobilePane = useWorkspaceStore((state) =>
    mobile ? state.panes.find((pane) => pane.id === state.focusedPaneId) : undefined,
  );
  const ownerPane = mobilePane ?? cascade;
  useEffect(() => {
    if (open && inspectedRef !== null) activitySidebarStore.getState().retainOpenView(inspectedRef);
  }, [open, inspectedRef]);
  // The watch detail resolves entity names from the evidence the session
  // transcript beside this surface already loaded. Only the Watches tab
  // mounts that detail; without a provider here the live route fell back to
  // raw ids.
  const entities = useMemo(
    () => (open && tab === "watches" && ref !== null ? sessionEntityViews({ sessionRef: ref, snapshot }) : undefined),
    [open, tab, ref, snapshot],
  );
  const subagents = useSubagentCounts(open ? ref : null);
  const treeCounts = useSubagentCounts(open && rootRef && rootRef !== ref ? rootRef : null);
  const tasks = useActivityTasks(open ? ref : null);
  const linksCount = useThreadsStore((state) =>
    open && ref !== null ? (state.threads.get(ref)?.sessionUrls.length ?? null) : null,
  );
  // Closed derives nothing: the sidebar is mounted for the whole desktop
  // session, and a location lookup plus recursive walk per polling update
  // duplicates the StatusBar's own derivation for a surface nothing shows.
  // biome-ignore lint/correctness/useExhaustiveDependencies: `resources` is the memo's invalidation key, not a value the memo reads (the store is read imperatively inside)
  const scope = useMemo(() => {
    if (!open || ref === null) return null;
    const derived = deriveScope(navigationStore.getState(), ref, snapshot, subagents, linksCount, tasks);
    if (ownerPane?.type !== "sessionZoom" || !derived.ancestryKnown) return derived;
    const params = parseZoomParams(ownerPane.params);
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
    const path = derived.path.map((crumb, index) =>
      index < offset ? crumb : { ...crumb, ref: scopes[index - offset]?.requestedRef ?? crumb.ref },
    );
    // The session entry focuses its existing main pane, never a new column.
    return { ...derived, path };
  }, [open, resources, ref, snapshot, subagents, linksCount, ownerPane, tasks]);
  const treeScope =
    open && tab === "agents" && treeRef
      ? deriveScope(navigationStore.getState(), treeRef, treeSnapshot, treeCounts)
      : null;
  const bodyScope = treeScope ?? scope;
  const { split, overlayRail, dockWidth } = useDesktopEdges();
  useMobileOverviewBack(mobile && open && scope !== null, sidebar, close, inspectedRef);
  // Following a breadcrumb replaces the trigger while the sheet remains
  // mounted. Return keyboard focus to the same tab on the new owner.
  const sheetOwner = mobile && open && scope ? inspectedRef : null;
  useEffect(() => {
    if (!sheetOwner) return;
    const frame = requestAnimationFrame(() =>
      strip.current?.querySelector<HTMLButtonElement>("[aria-selected=true]")?.focus({ preventScroll: true }),
    );
    return () => cancelAnimationFrame(frame);
  }, [sheetOwner]);
  const desktopVisible = !mobile && open && scope !== null;
  const minWidth = desktopVisible ? overviewWidthMin() : OVERVIEW_WIDTH_DEFAULT;
  const desiredRailWidth = desktopVisible && hasRail && !sidebarHidden && !overlayRail ? dockWidth : 0;
  const shouldYieldRail = overviewYieldsRail(viewportWidth, desiredRailWidth, minWidth);
  const activeRailWidth = shouldYieldRail ? 0 : desiredRailWidth;
  // Yield the left rail first. On smaller desktops dock Overview at
  // its minimum and let the cascade condense to a single reading column.
  const room = (viewportWidth ?? Infinity) - activeRailWidth;
  const overlay = desktopVisible && split && room < 560 + minWidth;
  const budget = Math.max(minWidth, room - SPLIT_READING_WIDTH);
  const maxWidth = desktopVisible
    ? Math.min(overviewWidthMax(viewportWidth, minWidth, activeRailWidth), split ? budget : Infinity)
    : OVERVIEW_WIDTH_DEFAULT;
  const displayWidth = desktopVisible
    ? Math.min(maxWidth, clampOverviewWidth(overviewWidth, viewportWidth, minWidth, activeRailWidth))
    : OVERVIEW_WIDTH_DEFAULT;
  useEffect(() => {
    if (!overlay) return;
    const frame = requestAnimationFrame(() => {
      if (!sidebar.current?.contains(document.activeElement))
        strip.current?.querySelector<HTMLButtonElement>("[aria-selected=true]")?.focus();
    });
    return () => cancelAnimationFrame(frame);
  }, [overlay]);
  useEffect(() => {
    const active = typeof document === "undefined" ? null : document.activeElement;
    const focusInYieldingRail =
      shouldYieldRail && active instanceof HTMLElement && active.closest("[data-sidebar-rail]") !== null;
    chromeStore.getState().setRailYieldedForOverview(shouldYieldRail);
    if (focusInYieldingRail) {
      (hideButton.current ?? strip.current?.querySelector<HTMLButtonElement>("[aria-selected=true]"))?.focus();
    }
  }, [shouldYieldRail]);
  useEffect(() => {
    if (mobile || !inspectedRef) return;
    let frame = 0;
    let cancelWait: (() => void) | undefined;
    const jump = (event: KeyboardEvent) => {
      if (
        event.code !== "KeyA" ||
        !event.shiftKey ||
        !event.altKey ||
        event.metaKey ||
        event.ctrlKey ||
        event.repeat ||
        !canUseAgentShortcut(event)
      )
        return;
      if (document.querySelector('[role="dialog"],[role="menu"],[data-rail-overlay]')) return;
      event.preventDefault();
      cancelWait?.();
      cancelAnimationFrame(frame);
      const origin = document.activeElement;
      activitySidebarStore.getState().openWith("agents");
      frame = requestAnimationFrame(() => {
        const { open, tab } = activitySidebarStore.getState();
        const panel = sidebar.current;
        const trigger = strip.current?.querySelector<HTMLButtonElement>("[aria-selected=true]");
        if (!open || tab !== "agents" || !panel || !trigger) return;
        if (document.activeElement !== origin && document.activeElement !== trigger) return;
        trigger.focus({ preventScroll: true });
        // Wait only for the initial tree. An empty result leaves focus on
        // the tab. Moving elsewhere cancels the jump even during a slow read.
        const observer = new MutationObserver(focusTree);
        function stop() {
          observer.disconnect();
          trigger?.removeEventListener("blur", stop);
          cancelWait = undefined;
        }
        function focusTree() {
          if (document.activeElement !== trigger || trigger?.getAttribute("aria-selected") !== "true") return stop();
          if (!panel?.querySelector("[data-agent-tree]")) return;
          stop();
          agentTreeTarget(panel)?.focus();
        }
        cancelWait = stop;
        trigger.addEventListener("blur", stop);
        observer.observe(panel, { childList: true, subtree: true });
        focusTree();
      });
    };
    window.addEventListener("keydown", jump);
    return () => {
      window.removeEventListener("keydown", jump);
      cancelWait?.();
      cancelAnimationFrame(frame);
    };
  }, [mobile, inspectedRef]);
  const Body = scope === null ? null : activityTabSpec(tab).Body;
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
      if (event.key !== "Escape" || event.defaultPrevented || event.isComposing) return;
      // Let the innermost focused disclosure handle the first Escape. Use
      // its trigger so controlled and persisted rows stay in sync.
      const target = event.target;
      const fold = target instanceof Element ? target.closest("details[open]") : null;
      const trigger = fold?.querySelector<HTMLElement>(":scope > summary");
      if (trigger && sidebar.current?.contains(trigger) && !trigger.matches('[aria-disabled="true"]')) {
        event.preventDefault();
        trigger.focus({ preventScroll: true });
        trigger.click();
        return;
      }
      close();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, close]);
  const hideControl =
    open && scope !== null && !hideHeaderClose && (mobile || overlay) ? (
      <IconButton
        ref={hideButton}
        label="Hide Overview"
        icon={<X size={19} />}
        variant="quiet"
        size="md"
        onClick={close}
      />
    ) : null;
  const scopeContent =
    open && scope !== null ? (
      <div className={CLASS.scope} data-overview-owner={inspectedRef ?? undefined}>
        <ScopeCrumbs
          compact={mobile || scope.path.length > 1}
          path={scope.path}
          hierarchy
          onNavigate={
            mobile && ownerPane?.type !== "sessionZoom"
              ? (ancestor) => {
                  // A breadcrumb changes the conversation under this sheet.
                  // Transfer the same inspection to it, including its tab.
                  activitySidebarStore.getState().close();
                  openSessionByRef(ancestor);
                  activitySidebarStore.getState().openFor(ancestor, tab);
                }
              : ownerPane?.type === "sessionZoom"
                ? (ancestor) => {
                    // The origin conversation never renders inside a
                    // separated inspector's cascade, and selecting it
                    // there is refused: its crumb routes to the
                    // retained origin pane instead of doing nothing.
                    const origin = cascadeOriginRef(ownerPane) === ancestor ? cascadeOrigin(ownerPane) : null;
                    if (origin) {
                      workspaceStore.getState().focusPane(origin.id);
                      activitySidebarStore.getState().selectOwner(ancestor);
                      return;
                    }
                    if (mobile) popAgentCascade(ownerPane.id, ancestor);
                    else if (hasRenderedColumn(ownerPane, cascadeOriginRef(ownerPane), ancestor))
                      focusAgentColumn(ownerPane.id, ancestor);
                    else openSessionByRef(ancestor);
                    activitySidebarStore.getState().selectOwner(ancestor);
                  }
                : undefined
          }
        />
        {!scope.ancestryKnown ? <span className={CLASS.pending}>Finding session context…</span> : null}
      </div>
    ) : null;
  return (
    <>
      {overlay && (
        <Button variant="quiet" tabIndex={-1} data-overview-dismiss="" aria-label="Dismiss Overview" onClick={close}>
          {null}
        </Button>
      )}
      <ReducedMotionPresence>
        {open && scope !== null && bodyScope !== null ? (
          <ActivitySidebarFrame
            overlay={overlay}
            mobile={mobile}
            sidebarRef={sidebar}
            width={displayWidth}
            transition={transition}
            exitTransition={exitTransition}
            edgeGutter={edgeGutter}
          >
            {anchorRef ? <span ref={anchorRef} hidden /> : null}
            <div className={mobile ? phoneStyles.head : CLASS.head}>
              {scopeContent}
              {hideControl}
            </div>
            <div role="tablist" className={styles.tabs} aria-label="Overview kind" ref={strip}>
              {ACTIVITY_TABS.map((spec, index) => {
                const Icon = sectionIcons[spec.id];
                const label = spec.chipLabel(
                  spec.id === "agents" && rootRef && rootRef !== ref
                    ? {
                        ...scope.counts,
                        activeSubagents: treeCounts?.active ?? null,
                        delegatesTotal: treeCounts?.total ?? null,
                      }
                    : scope.counts,
                );
                return (
                  <Button
                    variant="quiet"
                    key={spec.id}
                    role="tab"
                    title={spec.id === "agents" && !mobile ? `${label} · Alt+Shift+A` : label}
                    aria-keyshortcuts={spec.id === "agents" && !mobile ? "Alt+Shift+A" : undefined}
                    aria-label={label}
                    id={`${idPrefix}-tab-${spec.id}`}
                    aria-controls={panel}
                    aria-selected={tab === spec.id}
                    tabIndex={tab === spec.id ? 0 : -1}
                    onClick={() => activitySidebarStore.getState().setTab(spec.id)}
                    onKeyDown={(event) => {
                      if (event.shiftKey || event.ctrlKey || event.altKey || event.metaKey) return;
                      if (spec.id === "agents" && tab === "agents" && event.key === "ArrowDown") {
                        const row = agentTreeTarget(sidebar.current);
                        if (row) {
                          event.preventDefault();
                          row.focus();
                          return;
                        }
                      }
                      const n = ACTIVITY_TABS.length;
                      const next = (
                        { Home: 0, End: n - 1, ArrowLeft: (index + n - 1) % n, ArrowRight: (index + 1) % n } as Record<
                          string,
                          number
                        >
                      )[event.key];
                      if (next === undefined) return;
                      const target = ACTIVITY_TABS[next];
                      if (!target) return;
                      event.preventDefault();
                      activitySidebarStore.getState().setTab(target.id);
                      strip.current?.querySelectorAll("button")[next]?.focus();
                    }}
                  >
                    <span>{spec.label}</span>
                    <Icon size={17} strokeWidth={1.7} aria-hidden />
                  </Button>
                );
              })}
            </div>
            {tab !== "about" && tab !== "links" && <ActivitySummary tab={tab} counts={bodyScope.counts} />}
            <DisclosurePersistenceContext.Provider value={JSON.stringify([inspectedRef, tab])}>
              <ActivityBodyClock>
                {(now) => (
                  <EntityViewsProvider entities={entities} ownerRef={ref ?? undefined}>
                    <ActivityViewport
                      key={JSON.stringify([tab === "agents" ? bodyScope.leaf.ref : inspectedRef, tab])}
                      sessionRef={bodyScope.leaf.ref}
                      inspectedRef={inspectedRef ?? undefined}
                      tab={tab}
                      className={CLASS.body}
                      panel={{ id: panel, labelledBy: title }}
                    >
                      {Body === null ? null : <Body scope={bodyScope} now={now} currentAgent={currentAgent} />}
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
    </>
  );
}

function ActivitySummary({ tab, counts }: { tab: "agents" | "jobs" | "watches" | "tasks"; counts: ScopeCounts }) {
  const [amount, total, state] = (
    {
      agents: [counts.activeSubagents, counts.delegatesTotal, "active"],
      jobs: [counts.runningJobs, counts.jobsTotal, "running"],
      watches: [counts.armedWatches, counts.watchesTotal, "armed"],
      tasks: [counts.tasksSettled, counts.tasksTotal, "settled"],
    } as const
  )[tab];
  if (amount == null || !total) return null;
  return (
    <div className={styles.summary}>
      <span>
        {tab === "agents" && "All agents · "}
        <strong>{amount}</strong> of {total} {state}
      </span>
      {tab === "tasks" && <progress aria-label="Tasks settled" value={amount} max={total} />}
    </div>
  );
}

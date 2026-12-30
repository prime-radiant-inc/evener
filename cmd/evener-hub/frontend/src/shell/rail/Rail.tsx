import type { NavigationMutation, NavigationSessionSummary, Source } from "@evener/appwire-client";
import { errorText, LOCAL_HOST } from "@evener/appwire-client";
import { type ProjectSortKey, projectAddress } from "@evener/appwire-client/state/navigation";
import ListFilter from "lucide-react/icons/list-filter";
import {
  type CSSProperties,
  type KeyboardEvent,
  memo,
  type ReactNode,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { isIMECompositionKeydown } from "../../keybindings/dispatcher";
import { cascadeOriginRef } from "../../panes/zoom/inspectionOrigin";
import { parseZoomParams } from "../../panes/zoom/intent";
import {
  archivedListKey,
  loadMoreArchivedList,
  refreshArchivedList,
  useArchivedLists,
} from "../../stores/archivedList";
import { useConnectionStore } from "../../stores/connection";
import {
  selectDisplaySources,
  selectProjectResource,
  selectProjectSessionRefs,
  selectSessionArchived,
} from "../../stores/navigation/selectors";
import { buildShutdownConvergence } from "../../stores/navigation/shutdownConvergence";
import { navigationStore, useNavigationStore } from "../../stores/navigation/store";
import { syncOutlineCacheArchivedValue } from "../../stores/outlineTranscriptSync";
import {
  type ProjectSessionOrderPref,
  type SidebarGroupingPref,
  useDefaultSessionListStyle,
  usePrefsStore,
} from "../../stores/prefs";
import { sessionReadProgress, useSessionSeen } from "../../stores/readProgress";
import { threadsStore } from "../../stores/threads";
import {
  Button,
  Chevron,
  CloseIcon,
  ConfirmDialog,
  DisclosureHeading,
  EmptyState,
  Eyebrow,
  IconButton,
  Input,
  Menu,
  Popover,
  RadioGroup,
  Select,
  SidebarTab,
  Skeleton,
  Tooltip,
  Tree,
  type TreeProps,
  type TreeRowInfo,
  useToasts,
} from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { activitySidebarStore } from "../activitybar/activitySidebarStore";
import { useClient } from "../clientContext";
import { closePanesForDeletedSessions } from "../deletedSessionPanes";
import { EvenerMark } from "../EvenerMark";
import { iPhoneHost } from "../iPhoneHost";
import { LastAgentContext } from "../mobile/lastAgent";
import { navigationSearchTriggers, useDismissNavigationChrome } from "../navigationChrome";
import { navigate } from "../routing";
import { SESSION_ORDER_OPTIONS } from "../sessionOrder";
import { openSessionByRef } from "../sessionPlacement";
import { useIsMobile, useWebLayout } from "../useIsMobile";
import { currentSessionRef, useWorkspaceStore, workspaceStore } from "../workspace";
import {
  assignSessionPin,
  deleteProject,
  deleteSession,
  type NavigationMutationReceipt,
  partialFanOutNotice,
  projectOwnership,
  setArchived,
  setFavorite,
  setSessionArchived,
  unpinSession,
} from "./actions";
import { holdLiveBands, liveBandNodes, RAIL_BAND_ORDER, railLiveBands, railUnreadClassifier } from "./liveBands";
import { comparePinSections } from "./PinSectionPicker";
import styles from "./Rail.module.css";
import { RailCreateButton } from "./RailCreateButton";
import { RailNavigationActions } from "./RailNavigationActions";
import { RAIL_WIDTH_PROPERTY, RailResizeHandle } from "./RailResizeHandle";
import { RailFlatContext, RailRow, type RailRowActions } from "./RailRow";
import { ARCHIVED_SECTION_KEY } from "./railExpansion";
import { countSessionNodes, createRailFilterContext, filterRailNodes } from "./railFilter";
import { useHideRailCreateAction, useRailHeaderAction } from "./railHeaderAction";
import { MoreIcon, SidebarIcon, TuneIcon } from "./railIcons";
import {
  archivedCount,
  archivedProjectNodes,
  archivedSessionGroups,
  catalogOverflowNode,
  hostProjectNodes,
  type IsExpanded,
  type OverflowPage,
  type OverflowRailNode,
  overrideLookup,
  pinSectionDisclosureID,
  pinSectionOverflowNode,
  projectLoadExpansionKeys,
  projectNodes,
  projectNodesWithHostBranches,
  type RailGroupingMode,
  type RailNode,
  type RailPinSection,
  type RailProject,
  type RailSession,
  type RailUnreadOf,
  sectionOverflowNode,
  sessionNodes,
} from "./railNodes";
import { RailTickProvider, useRailArchiveDay } from "./railNow";
import { applyPending, buildPinSourceIndex, mutationReflected, type PendingOp } from "./railPending";
import { RailPlaceContext } from "./railPlace";
import {
  allRailProjects,
  holdProjectRows,
  nonEmpty,
  projectContinuationOffset,
  projectRootKey,
  projectRootKeyID,
  projectRootOrder,
  projectWireSortKey,
  railResources,
  resourceData,
  resourceState,
  withArchivedLists,
} from "./railResources";
import { isTopLevelSession } from "./sessionKind";
import { usePinSectionDialogs } from "./usePinSectionDialogs";
import { useProjectRootLoads } from "./useProjectRootLoads";
import { useRailReveal } from "./useRailReveal";

const CLASS = {
  rail: requireClass(styles.rail, "Rail.module.css", "rail"),
  header: requireClass(styles.header, "Rail.module.css", "header"),
  brand: requireClass(styles.brand, "Rail.module.css", "brand"),
  mark: requireClass(styles.mark, "Rail.module.css", "mark"),
  wordmark: requireClass(styles.wordmark, "Rail.module.css", "wordmark"),
  brandActions: requireClass(styles.brandActions, "Rail.module.css", "brandActions"),
  filterRow: requireClass(styles.filterRow, "Rail.module.css", "filterRow"),
  body: requireClass(styles.body, "Rail.module.css", "body"),
  parentScrollRail: requireClass(styles.parentScrollRail, "Rail.module.css", "parentScrollRail"),
  parentScrollRailCompact: requireClass(styles.parentScrollRailCompact, "Rail.module.css", "parentScrollRailCompact"),
  parentScrollBody: requireClass(styles.parentScrollBody, "Rail.module.css", "parentScrollBody"),
  section: requireClass(styles.section, "Rail.module.css", "section"),
  optionsPanel: requireClass(styles.optionsPanel, "Rail.module.css", "optionsPanel"),
  newSessionRow: requireClass(styles.newSessionRow, "Rail.module.css", "newSessionRow"),
  archiveOverflowObserver: requireClass(styles.archiveOverflowObserver, "Rail.module.css", "archiveOverflowObserver"),
};

interface RailSectionProps {
  title: string;
  inlineHeader?: boolean;
  action?: ReactNode;
  nodes: RailNode[];

  onToggle: (node: RailNode) => void;
  onActivate: (node: RailNode) => void;
  actions: RailRowActions;
  isRowSelected: (node: RailNode) => boolean | undefined;
  projectRetryCallback: (key: string) => () => void;
}

interface RailSectionShellProps extends Omit<RailSectionProps, "title"> {
  open?: boolean;
  onToggleOpen?: () => void;
  label: string;
  action?: ReactNode;
  eyebrow?: boolean;
}

// The section frame shared by the rail's disclosure sections: the heading
// (optionally an eyebrow, optionally carrying a menu action) and the tree it
// folds.
function RailSectionShell({
  label,
  action,
  eyebrow,
  inlineHeader,
  nodes,
  open = true,
  onToggleOpen,
  actions,
  projectRetryCallback,
  isRowSelected,
  ...tree
}: RailSectionShellProps) {
  const renderRow = useMemo(() => renderRailRow(actions, projectRetryCallback), [actions, projectRetryCallback]);
  return (
    <section className={CLASS.section} aria-label={inlineHeader ? label : undefined}>
      {!inlineHeader &&
        (onToggleOpen ? (
          <DisclosureHeading
            level={3}
            label={label}
            eyebrow={eyebrow}
            action={action}
            open={open}
            onOpenChange={onToggleOpen}
          />
        ) : (
          <div className={styles.sectionTitle}>
            <Eyebrow as="h3">{label}</Eyebrow>
            {action}
          </div>
        ))}
      {open && <RailTree nodes={nodes} renderRow={renderRow} isSelected={isRowSelected} {...tree} />}
    </section>
  );
}

// The rail's organize-by switcher: an icon-only quiet trigger in the
// Projects/Hosts heading action slot, opening the RadioGroup popover. The
// Tooltip carries the name the icon drops, and the popover states both the
// grouping and the order sessions read in inside each project + host.
function OrganizeByControl({
  mode,
  onChange,
  sessionOrder,
  onSessionOrderChange,
}: {
  mode: SidebarGroupingPref;
  onChange: (mode: SidebarGroupingPref) => void;
  sessionOrder: ProjectSessionOrderPref;
  onSessionOrderChange: (order: ProjectSessionOrderPref) => void;
}) {
  const [open, setOpen] = useState(false);
  return (
    <Popover
      open={open}
      onClose={() => setOpen(false)}
      trigger={
        <Tooltip label="Organize by">
          <IconButton
            label="Organize by"
            icon={<TuneIcon />}
            variant="quiet"
            size="sm"
            onClick={() => setOpen((current) => !current)}
          />
        </Tooltip>
      }
    >
      <div className={CLASS.optionsPanel}>
        <RadioGroup
          label="Organize by"
          value={mode}
          onChange={(value) => onChange(value as SidebarGroupingPref)}
          options={[
            { value: "host-project", label: "Host, then project" },
            { value: "project-host", label: "Project, then host" },
          ]}
        />
        <RadioGroup
          label="Session order"
          value={sessionOrder}
          onChange={(value) => onSessionOrderChange(value as ProjectSessionOrderPref)}
          options={SESSION_ORDER_OPTIONS}
        />
      </div>
    </Popover>
  );
}

// The Live section's session-order control: same quiet heading-action shape,
// ordering the sessions inside each attention band by creation time or recent
// activity.
function LiveSortControl({
  order,
  onChange,
}: {
  order: ProjectSessionOrderPref;
  onChange: (order: ProjectSessionOrderPref) => void;
}) {
  const [open, setOpen] = useState(false);
  return (
    <Popover
      open={open}
      onClose={() => setOpen(false)}
      trigger={
        <Tooltip label="Sort Live sessions">
          <IconButton
            label="Sort Live sessions"
            icon={<TuneIcon />}
            variant="quiet"
            size="sm"
            onClick={() => setOpen((current) => !current)}
          />
        </Tooltip>
      }
    >
      <div className={CLASS.optionsPanel}>
        <RadioGroup
          label="Live session order"
          value={order}
          onChange={(value) => onChange(value as ProjectSessionOrderPref)}
          options={SESSION_ORDER_OPTIONS}
        />
      </div>
    </Popover>
  );
}
interface NavigationRailRowProps {
  node: RailNode;
  info: TreeRowInfo;
  actions: RailRowActions;
  projectRetryCallback: (key: string) => () => void;
}
/** The reader's project session order, and the order a project read may name
 * on the wire: the opt-in recent-activity sort only when the connected hub
 * advertises it. An older hub refuses an unknown sortKey, so the rail there
 * keeps the default read and orders the rows it has. */
function useProjectSessionOrder(): { order: ProjectSessionOrderPref; wireSortKey: ProjectSortKey | "" } {
  const order = usePrefsStore((state) => state.projectSessionOrder);
  const hubSupportsProjectSort = useConnectionStore((state) => state.features?.navigationProjectSort === true);
  return { order, wireSortKey: projectWireSortKey(order, hubSupportsProjectSort) };
}
function ProjectNavigationRailRow({
  node,
  info,
  actions,
  projectRetryCallback,
}: NavigationRailRowProps & {
  node: Extract<RailNode, { kind: "project" }>;
}) {
  const projectKey = node.project.key;
  const { wireSortKey: projectWireOrder } = useProjectSessionOrder();
  const resourceError = useNavigationStore((state) => {
    const error = selectProjectResource(projectKey, projectWireOrder || undefined)(state)?.error;
    return error ? errorText(error) : undefined;
  });
  return (
    <RailRow
      node={node}
      info={info}
      actions={actions}
      resourceError={resourceError}
      retry={resourceError ? projectRetryCallback(projectKey) : undefined}
    />
  );
}
// Archived overflow rows load their next page automatically when scrolled into
// view (200px margin), while non-archive overflow rows keep explicit demand
// activation. Keying observation on the serialized page descriptor re-arms once
// a loaded page advances the cursor/offset without looping on unchanged errors.
function OverflowNavigationRailRow({
  node,
  info,
  actions,
}: Omit<NavigationRailRowProps, "projectRetryCallback"> & {
  node: OverflowRailNode;
}) {
  const pagesArchive =
    node.inArchive || node.pages.some((page) => page.tier === "archived" || page.catalog === "archived_projects");
  const autoLoadsArchivePages = pagesArchive && node.archiveFoldsCollapsed !== true;
  const pageKey = pagesArchive ? JSON.stringify(node.pages) : "";
  const activateRef = useRef(info.activate);
  activateRef.current = info.activate;
  const element = useRef<HTMLSpanElement>(null);

  // biome-ignore lint/correctness/useExhaustiveDependencies: pageKey re-arms observation after a loaded page advances the descriptor so a row still in view loads the next page while one pushed off-screen waits for scroll
  useEffect(() => {
    if (!autoLoadsArchivePages || typeof IntersectionObserver !== "function") return;
    const target = element.current;
    if (target === null) return;
    let active = true;
    let triggered = false;
    const observer = new IntersectionObserver(
      (entries) => {
        if (!active) return;
        const intersecting = entries.some((entry) => entry.isIntersecting);
        if (intersecting && !triggered) {
          triggered = true;
          activateRef.current();
        } else if (!intersecting) {
          triggered = false;
        }
      },
      { rootMargin: "200px" },
    );
    observer.observe(target);
    return () => {
      active = false;
      observer.disconnect();
    };
  }, [autoLoadsArchivePages, pageKey]);

  if (!autoLoadsArchivePages) return <RailRow node={node} info={info} actions={actions} />;
  return (
    <span ref={element} className={CLASS.archiveOverflowObserver}>
      <RailRow node={node} info={info} actions={actions} />
    </span>
  );
}
const NavigationRailRow = memo(function NavigationRailRow({
  node,
  info,
  actions,
  projectRetryCallback,
}: NavigationRailRowProps) {
  if (node.kind === "project") {
    return (
      <ProjectNavigationRailRow node={node} info={info} actions={actions} projectRetryCallback={projectRetryCallback} />
    );
  }
  if (node.kind === "overflow") {
    return <OverflowNavigationRailRow node={node} info={info} actions={actions} />;
  }
  return <RailRow node={node} info={info} actions={actions} />;
});
function renderRailRow(actions: RailRowActions, projectRetryCallback: (key: string) => () => void) {
  return (node: RailNode, info: TreeRowInfo) => (
    <NavigationRailRow node={node} info={info} actions={actions} projectRetryCallback={projectRetryCallback} />
  );
}
function isPassiveRailNode(node: RailNode): boolean {
  // The loading placeholder is the rail's one passive row: an Enter or expand
  // chord on it must not persist an expansion override for a row that cannot
  // expand.
  return node.kind === "loading";
}

/** The catalogs' "+N more projects" row, appended to whatever the section's
 * own nodes are - flat project rows today, host groups under the organize-by
 * setting. */
function withCatalogOverflow(
  nodes: RailNode[],
  overflow?: { remaining: number; offset: number; limit: number },
  overflowId?: string,
  overflowCatalog?: "projects" | "archived_projects" | "test_runs",
): RailNode[] {
  if (overflow && overflowId && overflowCatalog && overflow.remaining > 0) {
    return [
      ...nodes,
      ...catalogOverflowNode(overflowId, overflowCatalog, overflow.remaining, overflow.offset, overflow.limit),
    ];
  }
  return nodes;
}

/** The Projects tier under the organize-by setting: ONE decision pairs the
 * section's title with its node shape, so they cannot drift apart (the same
 * one-decision doctrine as projectPlacement in useRailReveal). */
function projectsTierFor(
  mode: RailGroupingMode,
  projects: readonly RailProject[],
  sources: readonly Source[],
  isExpanded: IsExpanded,
  unreadOf: RailUnreadOf,
): { title: string; nodes: RailNode[] } {
  switch (mode) {
    case "host-project":
      return { title: "Hosts", nodes: hostProjectNodes(projects, sources, isExpanded, unreadOf) };
    case "project-host":
      return { title: "Projects", nodes: projectNodesWithHostBranches(projects, sources, isExpanded, unreadOf) };
    default:
      // Flat rows name their launch host too: the display sources resolve
      // it (a local project to this hub, a remote-owned one to its host),
      // so a stale spawn draft cannot redirect the click and a host the
      // manifest has not named cannot fall back to this hub with the
      // remote working_dir.
      return { title: "Projects", nodes: projectNodes(projects, isExpanded, sources, unreadOf) };
  }
}

// A modal drawer keeps modified arrows inside the tree. Docked rails and
// tablet boards release them to session navigation and transcript scrolling.
function RailTree(props: Omit<TreeProps<RailNode>, "releaseModifierKeys">) {
  const inDrawer = useDismissNavigationChrome() !== null;
  const flat = useContext(RailFlatContext);
  return <Tree {...props} appearance={flat ? "flat" : undefined} releaseModifierKeys={!inDrawer} />;
}

function RailSection({ title, ...props }: RailSectionProps) {
  if (props.nodes.length === 0 && props.action === undefined) return null;
  return <RailSectionShell label={title} {...props} />;
}
interface PinnedRailSectionProps extends Omit<RailSectionProps, "title" | "nodes"> {
  open: boolean;
  onToggleOpen: () => void;
  section: RailPinSection;
  nodes?: RailNode[];
  unreadOf: RailUnreadOf;
  onRename: () => void;
  onDelete: () => void;
  projectRetryCallback: (key: string) => () => void;
}
function PinnedRailSection(props: PinnedRailSectionProps) {
  const { section, nodes, unreadOf, open, onToggleOpen, onRename, onDelete, ...tree } = props;
  return (
    <RailSectionShell
      label={section.name}
      action={
        <Menu
          variant="quiet"
          icon={<MoreIcon />}
          label={`Actions for ${section.name}`}
          items={[
            { id: "rename", label: "Rename", onSelect: onRename },
            { id: "delete", label: "Delete", onSelect: onDelete },
          ]}
        />
      }
      nodes={
        open
          ? (nodes ?? [
              ...sessionNodes(section.sessions ?? [], unreadOf),
              ...pinSectionOverflowNode(
                `pinsection:${section.id}`,
                section.id,
                section.remaining ?? 0,
                section.offset ?? section.sessions.length,
                section.limit ?? 50,
              ),
            ])
          : []
      }
      open={open}
      onToggleOpen={onToggleOpen}
      {...tree}
    />
  );
}

export interface RailProps {
  shellBrand?: boolean;
  onHide?: () => void;
  width?: number;
  onWidthChange?: (width: number) => void;
  revealTarget?: string | null;
  onRevealConsumed?: () => void;
  /** The normal rail owns its list scrolling. Mobile's Sheet can opt to own
   * the whole rail instead, so the rail grows with its content. */
  scrollOwner?: "rail" | "parent";
}

async function convergeMutation(result: unknown): Promise<void> {
  if (!isNavigationMutationReceipt(result)) return;
  await navigationStore.getState().applyNavigationMutation(result.navigation);
}
function isNavigationMutationReceipt(result: unknown): result is NavigationMutationReceipt {
  return (
    !!result &&
    typeof result === "object" &&
    "navigation" in result &&
    !!result.navigation &&
    typeof result.navigation === "object" &&
    "generation_id" in result.navigation &&
    "targets" in result.navigation
  );
}

// archiveSessionIdentity is the identity a session's archive decision is
// stored and read back under, and it is not the same string for every row
// (round eleven's high finding). A REMOTE row's decision is consulted under its
// host-qualified ref: web_api_tree.go's appThreadTreeEntries stamps a remote
// thread's meta.ID and LiveEntry.SessionID with ref.String() ("buildbox:t1"),
// and hubcore's decisionFor (tree.go) looks the stored key up verbatim - both
// for the tree rows that call it and for tierEligible (attention.go), which is
// handed the bare LiveEntry.SessionID. A LOCAL row's two ids are the bare
// session ID instead (tree.go builds local nodes with ID: m.ID; the local
// entries in web_api_tree.go carry SessionID: past.Meta.ID), and archive
// decisions reach the read model through archiveDecisions() verbatim
// (navigation_service.go's Capture), with no alias expansion - unlike favorites, which pass through
// ClassifyFavoriteDecisions.
//
// The write side normalizes, so those two spellings are ONE stored key rather
// than a consulted one and an inert one: app_archive.go runs the wire id
// through hubcore.NormalizeDecisionSessionID (internal/hubcore/archive.go),
// which collapses a "local:<id>" ref to exactly the bare session ID the read
// path above consults and keeps a host-qualified ref as sent. A "local:<id>"
// archive therefore neither lands on a second key nor goes unread; sending the
// bare id is this side matching the reader's own identity, not a correction of
// a key the server would otherwise store verbatim.
//
// Round ten sent the wire ref for every row: the optimistic hideSession overlay
// matches on that ref (railPending.ts), while the mutation's identity is the
// reader's key, which is why only the mutation identity changes here.
export function archiveSessionIdentity(session: NavigationSessionSummary): string {
  return session.host_id === "local" ? session.session_id : session.ref;
}

function NavigationRail({
  shellBrand = false,
  onHide,
  width,
  onWidthChange,
  revealTarget,
  onRevealConsumed,
  scrollOwner = "rail",
}: RailProps = {}) {
  const client = useClient();
  const navigationMode = useNavigationStore((state) => state.mode);
  const manifest = useNavigationStore((state) => state.manifest);
  const resourcesState = useNavigationStore((state) => state.resources);
  const expanded = useNavigationStore((state) => state.expanded);
  // The rail's organize-by setting. Host grouping turns on only when the
  // manifest has named a remote source, and the decision reads the DISPLAY
  // list (last-known): grouping is a layout fact, and the settled list
  // (selectSources) empties for the length of any revalidation, which would
  // blink the whole rail flat and back. Launchability stays on the settled
  // list where it belongs - the spawn picker reads it - so a host the fresh
  // manifest removed is still never launchable; the rail's SHAPE merely
  // keeps the last-known hosts until the read settles. The builders read
  // the display list too: a host group's online flag and label are display
  // facts, and a revalidation must not flip groups offline for the length
  // of the refresh (the same sticky contract the session rows' host chips
  // read). A hub with no configured hosts keeps today's rail exactly.
  const grouping = usePrefsStore((state) => state.sidebarGrouping);
  const setGrouping = usePrefsStore((state) => state.setSidebarGrouping);
  const setProjectSessionOrder = usePrefsStore((state) => state.setProjectSessionOrder);
  const liveSessionOrder = usePrefsStore((state) => state.liveSessionOrder);
  const setLiveSessionOrder = usePrefsStore((state) => state.setLiveSessionOrder);
  const { order: projectSessionOrder, wireSortKey: projectWireOrder } = useProjectSessionOrder();
  const displaySources = useNavigationStore(selectDisplaySources);
  const archiveDay = useRailArchiveDay();
  const hostGrouping = displaySources.some((source) => source.id !== LOCAL_HOST);
  const groupingMode: RailGroupingMode = hostGrouping ? grouping : "flat";
  const toasts = useToasts();
  // The session the workspace is showing, if any, marks its row as the selected
  // item. One subscription here, not one inside every section's Tree: a rail
  // renders several Trees, and each would re-render its whole subtree on every
  // pane open/focus/close. Only session rows are selectable - a project or
  // host row returns undefined, leaving it without a selected state rather
  // than asserting it is a non-selection.
  const agentNavigation = useContext(LastAgentContext);
  // The Sessions list represents the owning conversation. Keep its selection
  // separate from the active child used by the transcript and Overview.
  const visibleSessionRef = useWorkspaceStore((state) => {
    const pane = state.panes.find((candidate) => candidate.id === state.focusedPaneId);
    if (pane?.type === "sessionZoom") {
      return cascadeOriginRef(pane) ?? parseZoomParams(pane.params)?.source.params.ref ?? currentSessionRef(state);
    }
    return currentSessionRef(state);
  });
  const selectedSessionRef = agentNavigation?.selectedRoot ?? visibleSessionRef;
  const dismissNavigationChrome = useDismissNavigationChrome();
  const isRowSelected = (node: RailNode): boolean | undefined =>
    node.kind === "session" ? node.session.ref === selectedSessionRef : undefined;
  const isMobile = useIsMobile();
  const place = useContext(RailPlaceContext);
  const [initialPlace] = useState(() => place?.current);
  const [bandFilter, setBandFilter] = useState<(typeof RAIL_BAND_ORDER)[number] | null>(initialPlace?.band ?? null);
  const [filterQuery, setFilterQuery] = useState(initialPlace?.query ?? "");
  const [filterExpanded, setFilterExpanded] = useState<ReadonlyMap<string, boolean>>(() => new Map());
  const filterInputRef = useRef<HTMLInputElement>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  const railRef = useRef<HTMLDivElement>(null);
  // Edge controls add a slide surface between the list and its sheet.
  const scrollViewport = useCallback(() => {
    if (scrollOwner !== "parent") return bodyRef.current;
    return railRef.current?.closest<HTMLElement>("[data-overlay-body]") ?? railRef.current?.parentElement;
  }, [scrollOwner]);
  // On phones the sheet scrolls and the rail grows to its full content.
  // Moving only the inner body strands readers halfway down the new results.
  const resetResults = useCallback(() => {
    const viewport = scrollViewport();
    if (viewport) viewport.scrollTop = 0;
  }, [scrollViewport]);
  const updateFilterQuery = useCallback(
    (next: string) => {
      resetResults();
      setFilterQuery(next);
      setFilterExpanded(new Map());
    },
    [resetResults],
  );
  useEffect(() => {
    if (revealTarget) {
      setBandFilter(null);
      updateFilterQuery("");
    }
  }, [revealTarget, updateFilterQuery]);
  const clearFilter = useCallback(() => {
    if (!filterQuery) setBandFilter(null);
    updateFilterQuery("");
    filterInputRef.current?.focus();
  }, [filterQuery, updateFilterQuery]);
  const [deleteTarget, setDeleteTarget] = useState<RailProject | null>(null);
  const [pending, setPending] = useState<readonly PendingOp[]>([]);
  // The operations whose confirmation wait failed, with the receipt each one
  // still waits on.
  const [unconfirmed, setUnconfirmed] = useState<ReadonlyMap<PendingOp, NavigationMutation>>(() => new Map());
  const hideCreateAction = useHideRailCreateAction();
  const createAction = hideCreateAction ? null : (
    <RailCreateButton
      onCreate={() => {
        dismissNavigationChrome?.();
        navigate("/new");
      }}
    />
  );
  const overflowPagesInFlight = useRef(new Set<string>());
  const state = { ...navigationStore.getState(), resources: resourcesState, expanded };
  const archivedLists = useArchivedLists();
  const navigationBase = useMemo(
    () =>
      railResources(
        { ...navigationStore.getState(), resources: resourcesState },
        { order: projectSessionOrder, wireSortKey: projectWireOrder },
      ),
    [resourcesState, projectSessionOrder, projectWireOrder],
  );
  const base = useMemo(() => withArchivedLists(navigationBase, archivedLists), [navigationBase, archivedLists]);
  const resources = useMemo(
    () => applyPending(base, pending, { pinSources: buildPinSourceIndex(base) }),
    [base, pending],
  );
  const isExpanded = useMemo(() => overrideLookup(expanded), [expanded]);
  useEffect(() => {
    if (navigationMode !== "v3") return;
    if (!manifest)
      void navigationStore
        .getState()
        .loadManifest()
        .catch(() => undefined);
  }, [navigationMode, manifest]);

  const setRowExpanded = useCallback((id: string, value: boolean) => {
    navigationStore.getState().setRowExpanded(id, value);
  }, []);
  const { rootLoadsInFlight, loadProjectRoot, projectRetryCallback } = useProjectRootLoads(
    resources,
    navigationMode,
    isExpanded,
    groupingMode,
    projectWireOrder,
  );
  // A hydrated project with archived sessions loads its archived list. A
  // stale list refetches; one marked stale while it loads refetches once the
  // answer lands. A loaded list also refetches when the navigation count moves
  // to a total the list does not hold: rows were archived or unarchived
  // elsewhere (another client, the CLI, age). Reacting only to a move keeps two counts that disagree from
  // refetching without end, and a list an action already refreshed holds the
  // new total, so it is not fetched twice.
  const archivedCountsSeen = useRef(new Map<string, number>());
  useEffect(() => {
    for (const project of allRailProjects(resources)) {
      if (!project.loaded || !project.catalog) continue;
      const total = project.archived_total ?? 0;
      const { projectKey } = projectAddress(project.key);
      const key = archivedListKey(project.catalog, projectKey);
      const list = archivedLists[key];
      // A move seen while the list loads waits for the answer, which may carry
      // the old total.
      if (list?.loading) continue;
      const countMoved = archivedCountsSeen.current.get(key) !== total;
      archivedCountsSeen.current.set(key, total);
      if (!list) {
        if (total > 0) void refreshArchivedList(project.catalog, projectKey);
      } else if (list.stale || (countMoved && (!list.loaded || list.total !== total))) {
        void refreshArchivedList(project.catalog, projectKey);
      }
    }
  }, [resources, archivedLists]);
  const seen = useSessionSeen();
  // First run: adopt the newest update this browser has seen as the read
  // epoch, so a fleet that predates it does not arrive all unread.
  useEffect(() => {
    if (resources.live.length > 0 || resources.needsYou.length > 0)
      sessionReadProgress.adoptEpoch([...resources.live, ...resources.needsYou]);
  }, [resources.live, resources.needsYou]);
  const currentLiveBands = useMemo(
    () => railLiveBands(resources.live, resources.needsYou, seen.isSeen, liveSessionOrder),
    [resources.live, resources.needsYou, seen, liveSessionOrder],
  );
  // Every section reads unread through this one classifier, the same rule
  // Live's bands are stamped with, so a session bolds under a project or pin
  // exactly as it does in a band.
  const unreadOf = useMemo(() => {
    const classify = railUnreadClassifier(resources.needsYou, seen.isSeen);
    return (row: NavigationSessionSummary) => classify(row).unseen === true;
  }, [resources.needsYou, seen]);
  // A row that changes band is unmounted and mounted again under its new
  // fold, which would close a dialog opened from its menu and discard what
  // the reader typed there. While a row's own dialog is open the bands hold
  // still; closing it lets the rows settle where they belong. Only a row's
  // dialog counts: on a phone the rail itself sits inside a modal drawer.
  const [rowDialogs, setRowDialogs] = useState(0);
  const onRowDialogChange = useCallback((open: boolean) => {
    setRowDialogs((count) => Math.max(0, count + (open ? 1 : -1)));
  }, []);
  const dialogOpen = rowDialogs > 0;
  // Freeze the live order while the pointer is reading a row. Keep applying
  // fresh row facts; leave the hold on clicks, keyboard input or pointer exit.
  const [readingList, setReadingList] = useState(false);
  const shownLiveBands = useRef(currentLiveBands);
  const liveBands = useMemo(() => {
    const shown =
      dialogOpen || readingList
        ? holdLiveBands(shownLiveBands.current, currentLiveBands, dialogOpen ? "dialog" : "order")
        : currentLiveBands;
    shownLiveBands.current = shown;
    return shown;
  }, [currentLiveBands, dialogOpen, readingList]);
  // A project's rows leave the loaded root when a refresh re-ranks them (a
  // quiet session past the cutoff, a session that just finished work).
  // Unmounting the row that owns an open dialog would close it under the
  // reader, so the project lists hold their last rows the same way the bands do.
  const shownProjects = useRef(resources);
  const heldResources = useMemo(() => {
    if (!dialogOpen) {
      shownProjects.current = resources;
      return resources;
    }
    const shown = shownProjects.current;
    return {
      ...resources,
      projects: holdProjectRows(shown.projects, resources.projects),
      archivedProjects: holdProjectRows(shown.archivedProjects, resources.archivedProjects),
    };
  }, [resources, dialogOpen]);
  useRailReveal({
    revealTarget,
    onRevealConsumed,
    resources,
    liveBands,
    archivedLists,
    expansion: expanded,
    isExpanded,
    setRowExpanded,
    groupingMode,
    bodyRef,
    projectSortKey: projectWireOrder,
  });

  const filterCtx = useMemo(
    () => createRailFilterContext(filterQuery, displaySources, filterExpanded),
    [filterQuery, displaySources, filterExpanded],
  );
  const filtering = filterCtx !== null || bandFilter !== null;

  function handleFilterKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (isIMECompositionKeydown(event.nativeEvent)) return;
    if (event.key === "Enter" && filtering) {
      const first = bodyRef.current?.querySelector<HTMLButtonElement>('[data-testid="rail-row-title"]');
      if (first) {
        event.preventDefault();
        first.click();
      }
    } else if (event.key === "Escape" && (filterQuery.length > 0 || bandFilter)) {
      event.preventDefault();
      event.stopPropagation();
      clearFilter();
    } else if (event.key === "ArrowDown") {
      const target = bodyRef.current?.querySelector<HTMLElement>('[role="treeitem"][tabindex="0"]');
      if (!target) return;
      event.preventDefault();
      target.focus();
    }
  }

  function handleToggle(node: RailNode) {
    if (isPassiveRailNode(node)) return;
    const value = !node.expanded;
    if (filtering) setFilterExpanded((current) => new Map(current).set(node.id, value));
    else setRowExpanded(node.id, value);
    if (node.kind !== "project") return;
    // The in-flight guard and the loaded-row lookups both address the project
    // root this reader's order reads, so the key is derived once.
    const rootKey = projectRootKey(node.project.key, projectWireOrder);
    const rootKeyID = projectRootKeyID(node.project.key, projectWireOrder);
    if (!value) {
      // The in-flight guard is project-wide but one project renders several
      // nodes (host-first copies): clear it only when no other copy stays
      // expanded, or the load effect re-fires a duplicate concurrent load.
      // node.id is excluded because the memoized lookup still reads the
      // pre-toggle map, where this copy counts as expanded.
      const stillExpanded = projectLoadExpansionKeys(node.project, groupingMode).some(
        (id) =>
          id !== node.id &&
          (filtering ? filterExpanded.get(id) === true : isExpanded(id, node.project.default_expanded ?? false)),
      );
      if (!stillExpanded) rootLoadsInFlight.current.delete(rootKeyID);
      return;
    }
    if (
      resourceState(state, rootKey)?.normalized?.presence !== "gone" &&
      !resourceData(state, rootKey) &&
      !rootLoadsInFlight.current.has(rootKeyID)
    ) {
      loadProjectRoot(node.project.key);
    }
  }
  function toggleSection(key: string, defaultOpen: boolean) {
    if (filtering) {
      setFilterExpanded((current) => new Map(current).set(key, !(current.get(key) ?? true)));
      return;
    }
    setRowExpanded(key, !isExpanded(key, defaultOpen));
  }
  function openSession(session: RailSession) {
    // Dismiss first: selecting a session is the tap's own intent, whether or
    // not the placement changes focus, and the list must not cover the result.
    dismissNavigationChrome?.();
    // Only the explicit Resume action may redirect to the last child.
    openSessionByRef(session.ref, { topLevel: isTopLevelSession(session) });
  }
  function handleActivate(node: RailNode) {
    if (isPassiveRailNode(node)) return;
    if (node.kind === "overflow") {
      void revealOverflow(node);
      return;
    }
    if (node.kind === "session") {
      openSession(node.session);
      return;
    }
    handleToggle(node);
  }
  async function loadOverflowPage(page: OverflowPage): Promise<void> {
    if (page.projectKey && page.tier === "archived" && page.catalog) {
      await loadMoreArchivedList(page.catalog, projectAddress(page.projectKey).projectKey);
      return;
    }
    if (page.projectKey && page.tier) {
      const load = navigationStore.getState();
      // The page continues the reader's order once its root has answered.
      // Until then the rail renders the other order's root, which a page under
      // the reader's order would not join, so the root is read first: the sort
      // change effect already re-read the pages it could see.
      let order = projectRootOrder(load, page.projectKey, projectWireOrder);
      if (order !== projectWireOrder) {
        await Promise.resolve(
          projectWireOrder ? load.loadProject(page.projectKey, projectWireOrder) : load.loadProject(page.projectKey),
        ).catch(() => undefined);
        // A read that failed leaves the other order's root on screen, and the
        // page continues that one rather than vanishing.
        order = projectRootOrder(navigationStore.getState(), page.projectKey, projectWireOrder);
      }
      // A root that holds no rows to continue leaves the page at the offset the
      // overflow row carried.
      const offset = projectContinuationOffset(
        navigationStore.getState(),
        page.projectKey,
        page.tier,
        order,
        page.offset,
      );
      await (order
        ? load.loadProjectPage(page.projectKey, page.tier, offset, page.limit, order)
        : load.loadProjectPage(page.projectKey, page.tier, offset, page.limit));
      return;
    }
    if (page.section) {
      // A section page's failure is recorded on the resource and returned,
      // not thrown: the store resolves the request with the errored page so
      // the rows already loaded stay. Re-throw it here so revealOverflow's
      // one error path sees it, and the rail reports the failure instead of
      // looking like the activation did nothing. The page keeps its place in
      // the row, so the next activation retries it.
      const loaded = await navigationStore.getState().loadSection(page.section, page.offset, page.limit);
      if (loaded.error) throw loaded.error;
      return;
    }
    if (page.sectionId) {
      await navigationStore.getState().loadPinSection(page.sectionId, page.offset, page.limit);
      return;
    }
    if (page.catalog) await navigationStore.getState().loadCatalog(page.catalog, page.offset, page.limit);
  }
  async function revealOverflow(node: OverflowRailNode) {
    const pages = node.pages.slice(0, 1).filter((page) => {
      const key = JSON.stringify(page);
      if (overflowPagesInFlight.current.has(key)) return false;
      overflowPagesInFlight.current.add(key);
      return true;
    });
    try {
      await Promise.all(pages.map(loadOverflowPage));
    } catch (error) {
      toasts.push("error", `Couldn't load older sessions: ${errorText(error)}`);
    } finally {
      pages.forEach((page) => {
        overflowPagesInFlight.current.delete(JSON.stringify(page));
      });
    }
  }
  // One optimistic mutation's lifecycle: install the pending op, run the
  // mutation, converge the rail on its result, then clear the op only once the
  // rail can show the settled state. A failure that never converged keeps the
  // op installed - the read model still holds the old state, so removing the
  // guess would flip the row back with nothing else to show. It stays only
  // until the read model has caught up, whatever the hub then says.
  const runAction = useCallback(
    async function runAction<T>(
      fn: () => Promise<T>,
      failure: string,
      optimistic?: PendingOp | ((result: T) => PendingOp),
      propagate = false,
      onSuccess?: (result: T) => void,
    ) {
      let installed = typeof optimistic === "object" ? optimistic : undefined;
      let mutationCompleted = false;
      let converged = false;
      let receipt: NavigationMutationReceipt | undefined;
      if (installed) setPending((ops) => [...ops, installed as PendingOp]);
      try {
        const result = await fn();
        mutationCompleted = true;
        if (typeof optimistic === "function") {
          installed = optimistic(result);
          setPending((ops) => [...ops, installed as PendingOp]);
        }
        if (isNavigationMutationReceipt(result)) receipt = result;
        await convergeMutation(result);
        converged = true;
        onSuccess?.(result);
      } catch (error) {
        toasts.push("error", `${failure}: ${errorText(error)}`);
        if (propagate) throw error;
      } finally {
        const op = installed;
        if (op && (!mutationCompleted || converged)) setPending((ops) => ops.filter((other) => other !== op));
        else if (op && receipt) {
          const { navigation } = receipt;
          setUnconfirmed((ops) => new Map(ops).set(op, navigation));
        }
      }
    },
    [toasts.push],
  );
  useEffect(() => {
    const reflected = [...unconfirmed]
      .filter(([, navigation]) => mutationReflected({ manifest, resources: resourcesState }, navigation))
      .map(([op]) => op);
    if (reflected.length === 0) return;
    setUnconfirmed((ops) => new Map([...ops].filter(([op]) => !reflected.includes(op))));
    setPending((ops) => ops.filter((op) => !reflected.includes(op)));
  }, [unconfirmed, manifest, resourcesState]);
  const rowActions = useMemo<RailRowActions>(
    () => ({
      onRowDialogChange,
      onOpenOverview: (session) => {
        workspaceStore.getState().openPane("session", { ref: session.ref });
        activitySidebarStore.getState().openFor(session.ref);
      },
      onRenameSession: (session, name) =>
        runAction(
          () => threadsStore.getState().rename(session.ref, name),
          "Couldn't rename session",
          { kind: "sessionTitle", ref: session.ref, title: name },
          true,
        ),
      onForceStopSession: async (session) => {
        await runAction(
          () => threadsStore.getState().forceStop(session.ref),
          "Couldn't force shutdown session",
          undefined,
          true,
        );
        await runAction(
          () => threadsStore.getState().refreshThread(session.ref),
          "Session stopped; couldn't refresh its view",
        );
      },
      onShutdownSession: async (session) => {
        const convergence = buildShutdownConvergence(session.ref, {
          pinSectionId: session.pin_section_id,
          projectKey: session.project_key,
        });
        const invalidation = convergence.arm();
        try {
          await runAction(
            () => threadsStore.getState().shutdown(session.ref),
            "Couldn't shut down session",
            undefined,
            true,
          );
          await convergence.converge(invalidation);
        } catch (error) {
          invalidation.cancel();
          throw error;
        }
      },
      onPinSession: (session, target, section) =>
        runAction(
          () => assignSessionPin(client, session.ref, target),
          "Couldn't assign pinned session",
          (result) => {
            const assignedSection = section ?? {
              id: result.assignment.section.id,
              name: result.assignment.section.name,
              member_count: result.assignment.section.memberCount,
            };
            navigationStore.getState().trackPinSection(assignedSection.id);
            return {
              kind: "sessionPin",
              ref: session.ref,
              source: session,
              section: { ...assignedSection },
            };
          },
          true,
        ),
      onUnpinRequest: (session) =>
        runAction(
          () => unpinSession(client, session.ref),
          "Couldn't unpin session",
          { kind: "sessionUnpin", ref: session.ref },
          true,
        ),
      onToggleArchiveSession: (session) => {
        const archiving = session.tier !== "archived";
        return runAction(
          // The identity the decision is read back under, host for host - see
          // archiveSessionIdentity. Component 06a's round six was right that a
          // remote row's host-qualified ref is that identity; a local row sends
          // its bare session_id, the identity the read model consults, rather
          // than the wire ref (round eleven). The server would normalize either
          // spelling to that same key (app_archive.go runs the id through
          // hubcore.NormalizeDecisionSessionID), so this is the reader's own
          // identity being sent, not a workaround for an inert key.
          () => setSessionArchived(session.ref, archiving, toasts.push, archiveSessionIdentity(session)),
          "Couldn't update archive state",
          archiving ? { kind: "hideSession", ref: session.ref } : undefined,
          true,
        );
      },
      onDeleteSession: async (session) => {
        const optimistic: PendingOp = { kind: "hideSession", ref: session.ref };
        await runAction(
          () => deleteSession(client, session.ref, { includeChildren: Boolean(session.deletes_children) }),
          `Couldn't delete "${session.title}"`,
          optimistic,
          true,
          (result) => {
            closePanesForDeletedSessions(result.deleted);
            if (result.skipped.length)
              toasts.push(
                "warning",
                `Couldn't delete "${session.title}": ${result.skipped[0]?.reason ?? "still in use"}`,
              );
          },
        );
      },
      onToggleFavoriteProject: (project) => {
        const value = !project.favorite;
        void runAction(
          async () => {
            // A merged project's favorite is one decision per owning source.
            // The fan-out settles every owner, so a partial result is a commit
            // for the owners that answered: present the value the settled set
            // yields (the read side shows a favorite when any owner holds one)
            // and name the owners still holding the old decision. The row's own
            // favorite is what the settled set is derived from: it says whether
            // any owner held one, so a clear that missed an owner of a project
            // nobody had favorited cannot present the row as favorited.
            const result = await setFavorite(
              client,
              "project",
              project.key,
              value,
              project.sources,
              { favoritedBefore: project.favorite ?? false },
              project.members,
            );
            const notice = partialFanOutNotice(result.failedSources);
            if (notice) toasts.push("warning", `Favorite not updated everywhere: ${notice}`);
            return result;
          },
          "Couldn't update favorite",
          (result) => ({ kind: "projectFavorite", key: project.key, value: result.favorite }),
        );
      },
      onToggleArchiveProject: (project) => {
        const value = !(project.is_archived ?? false);
        const beforeRefs = selectProjectSessionRefs(project.key, navigationStore.getState());
        void runAction(
          async () => {
            const result = await setArchived(
              "project",
              project.key,
              value,
              project.working_dir,
              project.sources,
              project.members,
            );
            const notice = partialFanOutNotice(result.failedSources);
            if (notice) toasts.push("warning", `Archive state not updated everywhere: ${notice}`);
            return result;
          },
          "Couldn't update archive state",
          value ? { kind: "hideProject", key: project.key } : undefined,
          false,
          (result) => {
            const state = navigationStore.getState();
            for (const ref of new Set([...beforeRefs, ...selectProjectSessionRefs(project.key, state)])) {
              // Confirmed settled state wins; an unconfirmed unarchive or partial archive never guesses.
              const effective =
                selectSessionArchived(ref, state) ?? (value && result.failedSources.length === 0 ? true : undefined);
              if (effective !== undefined) void syncOutlineCacheArchivedValue(ref, effective);
            }
          },
        );
      },
      onDeleteProjectRequest: (project) => {
        // Deletion is local-only (the hub refuses any other source), and a
        // merged project — this hub's own rows plus a remote host's under the
        // same canonical ID and path — must never be answered with a delete of
        // the local project. Refuse before the confirmation dialog opens.
        const { hosts } = projectOwnership(project.sources);
        if (hosts.length > 0) {
          toasts.push(
            "error",
            `Couldn't delete "${project.name}": it also has sessions on ${hosts.join(", ")}, and deletion is local-only`,
          );
          return;
        }
        setDeleteTarget(project);
      },
    }),
    [client, runAction, toasts.push, onRowDialogChange],
  );
  const pinSectionDialogs = usePinSectionDialogs(runAction);
  function closeDeleteDialog() {
    setDeleteTarget(null);
  }
  async function confirmDelete() {
    const target = deleteTarget;
    if (!target) return;
    closeDeleteDialog();
    const optimistic: PendingOp = { kind: "hideProject", key: target.key };
    await runAction(
      () => deleteProject(target.key, target.working_dir ?? "", target.sources),
      "Couldn't delete project",
      optimistic,
      false,
      (result) => {
        closePanesForDeletedSessions(result.deleted);
        if (result.skipped.length)
          toasts.push(
            "warning",
            `Deleted ${result.deleted.length} session(s); ${result.skipped.length} could not be removed`,
          );
      },
    );
  }

  const pinSections = [...resources.pinSections].sort(comparePinSections);
  const unarchived = heldResources.projects;
  const archivedNodes: RailNode[] = [
    ...archivedProjectNodes(
      heldResources.archivedProjects,
      new Map(
        heldResources.archivedProjects
          .filter((p) => resourceData(state, projectRootKey(p.key, projectWireOrder)))
          .map((p) => [p.key, p]),
      ),
      isExpanded,
      displaySources,
      archiveDay,
    ),
    ...archivedSessionGroups(unarchived, isExpanded, displaySources, archiveDay),
  ];
  if (resources.catalogOverflow?.archived_projects) {
    const ov = resources.catalogOverflow.archived_projects;
    archivedNodes.push(
      ...catalogOverflowNode("catalog:archived_projects", "archived_projects", ov.remaining, ov.offset, ov.limit),
    );
  }
  const projectsTier = projectsTierFor(groupingMode, heldResources.projects, displaySources, isExpanded, unreadOf);
  let projectsSectionNodes = withCatalogOverflow(
    projectsTier.nodes,
    resources.catalogOverflow?.projects,
    "catalog:projects",
    "projects",
  );
  // Older hubs sort both kinds by name. Either fold can need the next page.
  const legacy = resources.catalogOverflow?.test_runs;
  if (legacy) {
    const more = catalogOverflowNode("catalog:test_runs", "test_runs", legacy.remaining, legacy.offset, legacy.limit);
    projectsSectionNodes = [...projectsSectionNodes, ...more];
    archivedNodes.push(...more.map((node) => ({ ...node, id: `archived:${node.id}`, inArchive: true })));
  }
  // A host-grouping fold born mid-session opens itself: a project-first
  // host branch, or a host-first copy that just gained rows. Left closed,
  // the branch hides rows that were visible a render ago (the project's
  // flat children) and the copy hides rows the reveal just brought -
  // either reads as data loss. Only folds born after the first render:
  // the first render keeps the collapsed per-host shape the grouping
  // ships with, and a fold that leaves and returns still respects an
  // explicit collapse from its earlier life. A layout effect so the rows
  // never paint a frame behind a closed fold.
  const seenHostFolds = useRef<ReadonlySet<string> | null>(null);
  const hostFoldIds = useMemo(() => {
    const ids = new Set<string>();
    for (const node of projectsSectionNodes) {
      // Project-first: the host branches inside a project row. A branch
      // renders only once it holds loaded rows, so its id arrives together
      // with the rows it must not hide.
      if (node.kind === "project") {
        for (const child of node.children) if (child.kind === "host") ids.add(child.id);
        continue;
      }
      // Host-first: the project copies inside a host group. A copy renders
      // as soon as the project claims the host, empty or not, so gate on
      // the rows: a copy with no session rows folds nothing away, while
      // one that just gained them must not stay closed.
      if (node.kind === "host") {
        for (const copy of node.children) {
          if (copy.kind === "project" && copy.children.some((row) => row.kind === "session")) {
            ids.add(copy.id);
          }
        }
      }
    }
    return ids;
  }, [projectsSectionNodes]);
  useLayoutEffect(() => {
    const handled = seenHostFolds.current;
    if (handled === null) {
      // The first DATA-BEARING render is the at-rest shape: nothing
      // auto-opens. The rail mounts before navigation data arrives (the
      // store starts with no manifest and no resources), so seeding on
      // the empty first commit would mark every fold that lands with
      // the data as a birth and auto-open the whole section on every
      // fresh load.
      if (projectsSectionNodes.length === 0) return;
      seenHostFolds.current = new Set(hostFoldIds);
      return;
    }
    // Open every newly seen fold in one pass: the store action reads the
    // latest map, so successive calls accumulate rather than clobber.
    const pendingFolds = [...hostFoldIds].filter((id) => !handled.has(id) && expanded.get(id) !== false);
    if (pendingFolds.length > 0) {
      seenHostFolds.current = new Set([...handled, ...pendingFolds]);
      for (const id of pendingFolds) setRowExpanded(id, true);
      return;
    }
    // Nothing pending: every current fold is handled, and ids that left
    // the tree drop out so a fold that returns re-opens (its rows came
    // back).
    seenHostFolds.current = new Set(hostFoldIds);
  }, [projectsSectionNodes, hostFoldIds, expanded, setRowExpanded]);
  const liveNodes = [
    // Live answers "who needs me" before "which machine": its rows sit in
    // attention bands in every grouping mode, and a row names its host only
    // where it is not the one most of Live runs on (liveBandNodes). The
    // needs-you section's own overflow rides inside its band: the band shows
    // the hub's tier, so the sessions its loaded pages have not reached are
    // the band's business and no one else's.
    ...liveBandNodes(liveBands, displaySources, isExpanded, resources.needsYouOverflow),
    ...sectionOverflowNode(
      "section:live",
      "live",
      resources.liveOverflow?.remaining ?? 0,
      resources.liveOverflow?.offset ?? 0,
      resources.liveOverflow?.limit ?? 50,
    ),
  ];
  const filterNodes = (nodes: RailNode[]) => (filterCtx ? filterRailNodes(nodes, filterCtx) : nodes);
  const matchingLiveNodes = filterNodes(liveNodes);
  const lastAgent = agentNavigation?.resume;
  const labels = { needsYou: "Needs you", working: "Working", idle: "Idle", waiting: "Waiting" };
  const emptyStatus = {
    needsYou: "No sessions need your attention",
    working: "No sessions are working",
    waiting: "No sessions are waiting",
    idle: "No idle sessions",
  };
  // At the resize floor, keep the same options available in one picker.
  const compactFilters = !isMobile && width !== undefined && width < 260;
  const statusOnly = bandFilter && !filterQuery.trim() ? bandFilter : null;
  function countBand(band: (typeof RAIL_BAND_ORDER)[number]) {
    const node = matchingLiveNodes.find((row) => row.kind === "band" && row.band === band);
    return node?.kind === "band" ? node.children.filter((child) => child.kind === "session").length : 0;
  }
  const liveMatches = bandFilter && filterCtx ? RAIL_BAND_ORDER.reduce((sum, band) => sum + countBand(band), 0) : 0;
  function changeBand(band: typeof bandFilter) {
    if (band === bandFilter) return;
    setBandFilter(band);
    setFilterExpanded(new Map());
    resetResults();
  }
  const visibleLiveNodes = bandFilter
    ? matchingLiveNodes.flatMap((node): RailNode[] => {
        if (node.kind === "overflow") return [node];
        if (node.kind !== "band" || node.band !== bandFilter) return [];
        return [...node.children];
      })
    : matchingLiveNodes;
  const visiblePinSections = bandFilter
    ? []
    : filterCtx
      ? pinSections.flatMap((section) => {
          const nodes = filterRailNodes(sessionNodes(section.sessions ?? [], unreadOf), filterCtx);
          return nodes.length > 0 ? [{ section, nodes }] : [];
        })
      : pinSections.map((section) => ({ section, nodes: undefined as RailNode[] | undefined }));
  const visibleProjectsNodes = bandFilter ? [] : filterNodes(projectsSectionNodes);
  const visibleArchivedNodes = bandFilter ? [] : filterNodes(archivedNodes);
  const hasFilteredMatches =
    !filtering ||
    visiblePinSections.length > 0 ||
    [visibleLiveNodes, visibleProjectsNodes, visibleArchivedNodes].some((list) => list.length > 0);
  const sectionOpen = (key: string, defaultOpen: boolean) =>
    filtering ? (filterExpanded.get(key) ?? true) : isExpanded(key, defaultOpen);
  const resourceLoading = [...resourcesState.values()].some((resource) => resource.loading);
  const loading =
    navigationMode === "unknown" || (navigationMode === "v3" && (!manifest || manifest.loading || resourceLoading));
  const manifestError = manifest?.error ? errorText(manifest.error) : null;
  const resourceError = [...resourcesState.values()].find((resource) => resource.error)?.error;
  const loadError =
    manifestError ??
    (resourceError ? errorText(resourceError) : null) ??
    (navigationMode === "error" ? "Navigation resources are unavailable" : null);
  // A row the bands are holding for its open dialog keeps the tree mounted
  // even when it was the last thing the sections supplied.
  const displayed = nonEmpty(resources) || RAIL_BAND_ORDER.some((band) => liveBands[band].length > 0);
  const organizeAction =
    hostGrouping && !filtering && !bandFilter ? (
      <OrganizeByControl
        mode={grouping}
        onChange={setGrouping}
        sessionOrder={projectSessionOrder}
        onSessionOrderChange={setProjectSessionOrder}
      />
    ) : undefined;
  const headerAction = useRailHeaderAction();
  const parentOwnsScroll = scrollOwner === "parent";
  // A drawer unmounts on navigation. Restore once, then leave the reader's
  // scroll alone as activity and relative timestamps change under the cursor.
  // Remember the last visible position, even if the user scrolls the
  // selected row out of view to pick their next session.
  const positions = useRef(new Map<string, number>());
  const restored = useRef(false);
  const lastSelection = useRef(initialPlace?.selected);
  useLayoutEffect(() => {
    const body = bodyRef.current;
    const viewport = scrollViewport();
    if (!body || !viewport || !displayed) return;
    if (!restored.current) {
      restored.current = true;
      if (initialPlace && !revealTarget) viewport.scrollTop = initialPlace.scrollTop;
    }
    const positionKey = JSON.stringify([selectedSessionRef, filterQuery, bandFilter, grouping]);
    let cachedRow: HTMLElement | undefined;
    const currentRow = () => {
      if (cachedRow?.isConnected && cachedRow.dataset.sessionRef === selectedSessionRef) return cachedRow;
      cachedRow = Array.from(body.querySelectorAll<HTMLElement>("[data-session-ref]")).find(
        (row) => row.dataset.sessionRef === selectedSessionRef,
      );
      return cachedRow;
    };
    if (revealTarget || !selectedSessionRef) {
      lastSelection.current = selectedSessionRef;
    } else if (lastSelection.current !== selectedSessionRef) {
      const selected = currentRow();
      if (selected) {
        lastSelection.current = selectedSessionRef;
        const item = (selected.closest('[role="treeitem"]') ?? selected).getBoundingClientRect();
        const bounds = viewport.getBoundingClientRect();
        const top = parentOwnsScroll
          ? (railRef.current?.querySelector('[data-testid="rail-header"]')?.getBoundingClientRect().bottom ??
            bounds.top)
          : bounds.top;
        // Only move the rail, never move focus or scroll the session pane.
        if (item.top < top || item.bottom > bounds.bottom) {
          const previous = positions.current.get(positionKey);
          const offset =
            previous === undefined
              ? (bounds.bottom - top - item.height) / 2
              : Math.min(previous, Math.max(0, bounds.bottom - top - item.height));
          viewport.scrollTop += item.top - top - offset;
        }
      } else if (
        filtering &&
        RAIL_BAND_ORDER.some((band) => liveBands[band].some((row) => row.session.ref === selectedSessionRef))
      ) {
        // An external switch can target a session hidden by the previous filter.
        setBandFilter(null);
        updateFilterQuery("");
      }
    }
    const remember = () => {
      if (parentOwnsScroll || !selectedSessionRef) return;
      const selected = currentRow();
      if (!selected) return;
      const item = (selected.closest('[role="treeitem"]') ?? selected).getBoundingClientRect();
      const bounds = viewport.getBoundingClientRect();
      if (item.top < bounds.top || item.bottom > bounds.bottom) return;
      const map = positions.current;
      map.delete(positionKey);
      if (map.size >= 64) {
        const oldest = map.keys().next();
        if (!oldest.done) map.delete(oldest.value);
      }
      map.set(positionKey, item.top - bounds.top);
    };
    remember();
    viewport.addEventListener("scroll", remember, { passive: true });
    return () => {
      viewport.removeEventListener("scroll", remember);
      if (place)
        place.current = {
          query: filterQuery,
          band: bandFilter,
          scrollTop: viewport.scrollTop,
          selected: lastSelection.current,
        };
    };
  }, [
    displayed,
    grouping,
    parentOwnsScroll,
    scrollViewport,
    initialPlace,
    revealTarget,
    selectedSessionRef,
    filtering,
    liveBands,
    updateFilterQuery,
    place,
    filterQuery,
    bandFilter,
  ]);
  const showBrand = dismissNavigationChrome === null || !isMobile;
  const railClassName = parentOwnsScroll
    ? hideCreateAction
      ? `${CLASS.rail} ${CLASS.parentScrollRail} ${CLASS.parentScrollRailCompact}`
      : `${CLASS.rail} ${CLASS.parentScrollRail}`
    : CLASS.rail;
  return (
    <div
      className={railClassName}
      ref={railRef}
      data-testid="rail"
      data-mobile-list={isMobile || undefined}
      data-desktop-list={isMobile ? undefined : compactFilters ? "compact" : "standard"}
      data-sidebar-rail
      style={width === undefined ? undefined : ({ [RAIL_WIDTH_PROPERTY]: `${width}px` } as CSSProperties)}
    >
      {width !== undefined && onWidthChange && (
        <RailResizeHandle width={width} onCommit={onWidthChange} railRef={railRef} />
      )}
      {(showBrand || isMobile) && (
        <div className={CLASS.header} data-testid="rail-header">
          {showBrand && (
            <div data-testid="rail-brand" data-shell-brand={shellBrand || undefined} className={CLASS.brand}>
              {!shellBrand && <EvenerMark className={CLASS.mark} testId="rail-mark" />}
              {!iPhoneHost() && (
                <span data-testid="rail-wordmark" className={CLASS.wordmark}>
                  evener
                </span>
              )}
              <div className={CLASS.brandActions}>
                <RailNavigationActions />
                {onHide ? (
                  <IconButton
                    data-rail-toggle=""
                    aria-pressed="true"
                    label="Hide Sessions"
                    icon={<SidebarIcon />}
                    variant="quiet"
                    size="md"
                    onClick={onHide}
                  />
                ) : (
                  headerAction
                )}
              </div>
            </div>
          )}
          <div className={CLASS.filterRow}>
            <Input
              ref={filterInputRef}
              type="text"
              role="searchbox"
              fill
              value={filterQuery}
              onChange={(event) => updateFilterQuery(event.target.value)}
              onKeyDown={handleFilterKeyDown}
              placeholder={isMobile || compactFilters ? "Filter sessions" : "Filter sessions or projects"}
              aria-label="Filter sessions"
              autoComplete="off"
              data-testid="rail-filter"
            />
            {(filterQuery.length > 0 || (compactFilters && bandFilter)) && (
              <IconButton
                data-testid="rail-filter-clear"
                label={filterQuery ? "Clear query" : "Clear status filter"}
                icon={<CloseIcon />}
                variant="quiet"
                size="sm"
                onClick={clearFilter}
              />
            )}
            {displayed && !compactFilters && liveNodes.length > 0 && (
              <LiveSortControl order={liveSessionOrder} onChange={setLiveSessionOrder} />
            )}
            {displayed && compactFilters && (
              <span
                className={styles.filterBand}
                data-active={bandFilter !== null}
                title={bandFilter ? "Change status filter" : "Filter live sessions by status"}
              >
                <ListFilter aria-hidden="true" size={17} strokeWidth={1.8} />
                <Select
                  ariaLabel="Filter live sessions"
                  value={bandFilter ?? ""}
                  onChange={(event) => {
                    changeBand(RAIL_BAND_ORDER.find((key) => key === event.target.value) ?? null);
                  }}
                  options={[
                    { value: "", label: "All sessions" },
                    ...RAIL_BAND_ORDER.filter(
                      (band) => band !== "waiting" || liveBands.waiting.length > 0 || bandFilter === band,
                    ).map((band) => ({ value: band, label: `${labels[band]} (${countBand(band)})` })),
                  ]}
                />
              </span>
            )}
          </div>
          {displayed && !compactFilters && (
            <fieldset aria-label="Filter live sessions" className={isMobile ? styles.mobileBands : styles.desktopBands}>
              <SidebarTab aria-pressed={!bandFilter} onClick={() => changeBand(null)}>
                All
              </SidebarTab>
              {RAIL_BAND_ORDER.map((band) => {
                if (band === "waiting" && !liveBands.waiting.length && bandFilter !== band) return null;
                const count = countBand(band);
                return (
                  <SidebarTab
                    key={band}
                    data-status={band}
                    aria-pressed={bandFilter === band}
                    onClick={() => changeBand(band)}
                  >
                    {labels[band]} <span>{count}</span>
                  </SidebarTab>
                );
              })}
            </fieldset>
          )}
          {lastAgent && !filtering && (
            <nav className={styles.resumeAgent} aria-label="Last agent">
              <Button
                variant="quiet"
                size="sm"
                wrap
                aria-label={lastAgent.root ? `Open main session: ${lastAgent.root}` : "Open main session"}
                onClick={() => {
                  dismissNavigationChrome?.();
                  openSessionByRef(lastAgent.rootRef, { topLevel: true });
                }}
              >
                {lastAgent.root || "Main session"}
              </Button>
              <Chevron direction="right" size={16} />
              <Button
                variant="quiet"
                size="sm"
                wrap
                onClick={() => {
                  dismissNavigationChrome?.();
                  openSessionByRef(lastAgent.ref);
                }}
              >
                Resume <strong>{lastAgent.label}</strong>
              </Button>
            </nav>
          )}
        </div>
      )}
      {/* The rail's clock (railNow.tsx): rows derive their relative stamps from
        it, and archived date folds rebuild when the local day changes. */}
      <div
        className={parentOwnsScroll ? `${CLASS.body} ${CLASS.parentScrollBody}` : CLASS.body}
        ref={bodyRef}
        onPointerOver={(event) => {
          if (event.pointerType === "mouse" && event.target instanceof Element)
            setReadingList(Boolean(event.target.closest("[data-live-state]")));
        }}
        onPointerLeave={() => setReadingList(false)}
        onClickCapture={() => setReadingList(false)}
        onKeyDownCapture={() => setReadingList(false)}
      >
        {loading && !displayed && <Skeleton lines={6} />}
        {!loading && !displayed && loadError && (
          <EmptyState
            title="Couldn't load sessions"
            hint={loadError}
            action={
              <Button size="sm" onClick={() => void navigationStore.getState().loadManifest()}>
                Retry
              </Button>
            }
          />
        )}
        {!loading && !displayed && !loadError && manifest && <EmptyState title="No sessions yet" />}
        {!displayed && manifest && organizeAction !== undefined && (
          <RailSection
            title={projectsTier.title}
            action={organizeAction}
            nodes={[]}
            onToggle={handleToggle}
            onActivate={handleActivate}
            actions={rowActions}
            isRowSelected={isRowSelected}
            projectRetryCallback={projectRetryCallback}
          />
        )}
        {displayed && !hasFilteredMatches && (
          <div role="status">
            <EmptyState
              size="compact"
              reason="empty"
              title={
                statusOnly
                  ? emptyStatus[statusOnly]
                  : bandFilter
                    ? `No matches in ${labels[bandFilter]} for “${filterQuery.trim()}”`
                    : "No matching sessions"
              }
            />
            {filterCtx && (
              <div className={styles.filterRecovery}>
                {liveMatches > 0 && (
                  <Button
                    variant="link"
                    onClick={() => {
                      changeBand(null);
                      filterInputRef.current?.focus();
                    }}
                  >
                    Show {liveMatches} across all statuses
                  </Button>
                )}
                <Button
                  variant="link"
                  data-search-trigger="true"
                  data-search-query={filterQuery.trim()}
                  ref={(button) => {
                    if (button && dismissNavigationChrome)
                      navigationSearchTriggers.set(button, dismissNavigationChrome);
                  }}
                >
                  Search all sessions
                </Button>
                {bandFilter && (
                  <Button
                    variant="link"
                    onClick={() => {
                      changeBand(null);
                      clearFilter();
                    }}
                  >
                    Reset filters
                  </Button>
                )}
              </div>
            )}
          </div>
        )}
        {displayed && hasFilteredMatches && (
          <>
            <RailSection
              title="Live"
              inlineHeader={!compactFilters}
              action={
                !compactFilters || visibleLiveNodes.length === 0 ? undefined : (
                  <LiveSortControl order={liveSessionOrder} onChange={setLiveSessionOrder} />
                )
              }
              nodes={visibleLiveNodes}
              onToggle={handleToggle}
              onActivate={handleActivate}
              actions={rowActions}
              isRowSelected={isRowSelected}
              projectRetryCallback={projectRetryCallback}
            />
            {visiblePinSections.map(({ section, nodes }) => (
              <PinnedRailSection
                key={section.id}
                section={section}
                nodes={nodes}
                unreadOf={unreadOf}
                open={sectionOpen(pinSectionDisclosureID(section.id), true)}
                onToggleOpen={() => toggleSection(pinSectionDisclosureID(section.id), true)}
                onRename={() => pinSectionDialogs.openRename(section)}
                onDelete={() => void pinSectionDialogs.requestDelete(section)}
                onToggle={handleToggle}
                onActivate={handleActivate}
                actions={rowActions}
                isRowSelected={isRowSelected}
                projectRetryCallback={projectRetryCallback}
              />
            ))}
            <RailSection
              title={projectsTier.title}
              action={organizeAction}
              nodes={visibleProjectsNodes}
              onToggle={handleToggle}
              onActivate={handleActivate}
              actions={rowActions}
              isRowSelected={isRowSelected}
              projectRetryCallback={projectRetryCallback}
            />
            {visibleArchivedNodes.length > 0 && (
              <RailSectionShell
                label={`Archived sessions (${filtering ? countSessionNodes(visibleArchivedNodes) : archivedCount(resources.archivedProjects, unarchived)})`}
                eyebrow
                open={sectionOpen(ARCHIVED_SECTION_KEY, false)}
                onToggleOpen={() => toggleSection(ARCHIVED_SECTION_KEY, false)}
                nodes={visibleArchivedNodes}
                onToggle={handleToggle}
                onActivate={handleActivate}
                actions={rowActions}
                isRowSelected={isRowSelected}
                projectRetryCallback={projectRetryCallback}
              />
            )}
          </>
        )}
        {/* A parent-owned scroller must keep the sticky action inside its content. */}
        {parentOwnsScroll && createAction && <div className={CLASS.newSessionRow}>{createAction}</div>}
      </div>
      {/* Anchor Create to the rail while desktop rows scroll underneath. */}
      {!parentOwnsScroll && createAction && <div className={CLASS.newSessionRow}>{createAction}</div>}
      {pinSectionDialogs.dialogs}
      <ConfirmDialog
        open={deleteTarget !== null}
        title="Delete project?"
        confirmLabel="Delete"
        onConfirm={() => void confirmDelete()}
        onCancel={closeDeleteDialog}
      >
        {deleteTarget &&
          `Permanently delete every session in "${deleteTarget.name}", including their subagents? This removes their transcripts and cannot be undone.`}
      </ConfirmDialog>
    </div>
  );
}

export function Rail(props: RailProps = {}) {
  const layout = useWebLayout();
  const style = usePrefsStore((state) => state.sessionListStyle[layout]);
  const automatic = useDefaultSessionListStyle(layout);
  const flat = (style === "auto" ? automatic : style) === "flat";
  return (
    <RailFlatContext.Provider value={flat}>
      <RailTickProvider>
        <NavigationRail {...props} />
      </RailTickProvider>
    </RailFlatContext.Provider>
  );
}

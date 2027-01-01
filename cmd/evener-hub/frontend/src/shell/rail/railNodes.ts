// railNodes.ts is the pure tree-shaping layer between navigation resources
// data and the widgets/tree Tree widget: it decides row identity, the
// project/host grouping, and (given the caller's own expand-state map) each
// branch's `expanded` flag. No React, no fetching - the navigation store owns
// the expand map, and Rail.tsx owns the lazily-loaded archived project detail
// map and the manifest's launch sources. Rail wires the results into <Tree>.
//
// Primary navigation session rows are flat and carry compact own-session
// counters. Archived lists separately retain fork-original conversations as
// nested session rows; delegate/job/watch detail belongs to session activity.

import {
  approvalWaiting,
  type NavigationProjectMember,
  type NavigationSessionSummary,
  type Source,
} from "@evener/appwire-client";
import {
  type Band,
  type BoardState,
  canonicalHostId,
  orderedHosts,
  projectHostIds as ownerHostIds,
  projectNodeExpansionKey,
} from "@evener/appwire-client/state/navigation";
import {
  ARCHIVE_DATE_BUCKETS,
  type ArchiveDateBucket,
  archiveDateBucket,
  archiveDateDayKey,
  archivedSessionAnchor,
} from "./archiveDate";

export type TreeTier = "current" | "recent" | "archived";

/** Resource summaries adapted to the presentation contract at the rail edge.
 *
 * Carries NO preformatted age: a relative stamp is wall-clock-dependent, so the
 * adapter computing one would freeze it at whatever the summary read when it
 * arrived (the sidebar's idle "stays 'now'" bug). Rows derive it from the
 * summary's own `updated_at` anchor against the rail clock. */
export interface RailSession extends NavigationSessionSummary {
  row_id: string;
  tier?: string;
  pin_section_id?: string;
  model?: string;
  // Fork-only inline children from archived lists; normalized graph rows
  // remain flat.
  children: RailSession[];
  project_key?: string;
}

/** One rule for which session rows are unread. Every builder that can stamp a
 * row takes it, so the verdict has a single source. */
export type RailUnreadOf = (row: RailSession) => boolean;

/** No row is unread: what a builder stamps when its caller has no rule. */
const nothingUnread: RailUnreadOf = () => false;

export interface RailProject {
  key: string;
  name: string;
  working_dir?: string;
  rollup_state?: string;
  rollup_live?: number;
  rollup_attn?: number;
  default_expanded?: boolean;
  more_current?: number;
  more_recent?: number;
  more_archived?: number;
  worktrees?: number;
  is_archived?: boolean;
  favorite?: boolean;
  // The navigation summary's owning sources ("local" for this hub's own
  // sessions, a configured host name for each remote host's). Project-level
  // mutations are keyed by (source, project ID), so the rail passes them
  // through to favorite/archive/delete instead of letting the request default
  // to this hub's own project of the same ID or path.
  sources?: string[];
  /** The per-source projects coalesced into this row when it folded a git
   * repository across hosts; absent on an ordinary project. */
  members?: NavigationProjectMember[];
  session_count?: number;
  /** The catalog the project was listed in; its archived list is keyed by it. */
  catalog?: "projects" | "archived_projects" | "test_runs";
  /** The navigation summary's archived session count. A loaded archived list
   * whose total differs is stale (rows were archived elsewhere) and refetches. */
  archived_total?: number;
  sessions: RailSession[];
  loaded?: boolean;
  resourceError?: string;
  nextOffsets?: Partial<Record<TreeTier, number>>;
}

export interface RailPinSection {
  id: string;
  name: string;
  member_count?: number;
  sessions: RailSession[];
  remaining?: number;
  offset?: number;
  limit?: number;
}

import type { TreeNode as WidgetTreeNode } from "../../widgets";

export interface SessionRailNode extends WidgetTreeNode {
  kind: "session";
  session: RailSession;
  // Archived rows may disclose fork originals; other session rows are leaves.
  children: RailNode[];
  // Set only on the ROOT rows of a flat cross-project tier - the ones
  // sessionNodes builds (Live, Needs-you, Pinned): those rows name their
  // project and suppress the pin star, wherever host grouping nests them.
  // RailRow reads this mark instead of nesting depth: host subheaders put
  // tier roots at depth 1, where project rows sit too, so depth no longer
  // separates the two shapes.
  crossProjectTier?: boolean;
  // Set only on a row inside one of Live's bands: the attention class the
  // band was chosen from, which the row's why line is read from too.
  live?: BoardState;
  liveBand?: RailBand;
  // A Live row with replies this browser has not read. Read progress, not a
  // status: the row's band and signal dot are unaffected by it.
  unseen?: boolean;
  // A Live row's host, present only where the row has to name it (see
  // liveBandNodes).
  liveHost?: { label: string; online: boolean };
}

/** Live's bands as the rail shows them: the shared attention model's three,
 * plus the Waiting band the rail splits out of the shared Working band
 * (liveBands.ts). */
export type RailBand = Band | "waiting";

/** One of Live's bands as a tree branch (liveBands.ts). The band is a fold:
 * collapsing it hides its rows and keeps its count. Usually session rows; the
 * Needs-you band also holds its own "+N older" row while the tier holds more
 * sessions than its loaded pages, so folding the band puts that away with the
 * rows it speaks for. */
export interface BandRailNode extends WidgetTreeNode {
  kind: "band";
  band: RailBand;
  children: RailNode[];
}

/** One calendar bucket of an archived project's rows: a fold RailRow renders
 * with the rail's own branch-row anatomy. Archived sessions render in exactly
 * one bucket; the bucket id is stable for its containing project/group fold. */
export interface ArchiveDateRailNode extends WidgetTreeNode {
  kind: "archive-date";
  bucket: ArchiveDateBucket;
  children: RailNode[];
}

export interface ProjectRailNode extends WidgetTreeNode {
  kind: "project";
  project: RailProject;
  // The label RailRow actually renders: project.name, decorated with a
  // distinguishing path segment when it collides with a sibling's name in
  // the same list (see projectDisplayLabels). Optional so a hand-built test
  // double can omit it and still render the plain name via RailRow's own
  // fallback.
  displayName?: string;
  // Usually SessionRailNode[]; an archived project not yet hydrated (see
  // archivedProjectNodes) instead gets a single LoadingRailNode child so it
  // still renders a chevron before its real sessions have loaded.
  children: RailNode[];
  resourceError?: string;
  retry?: () => void;
  // The host a row's launch affordances target, not this hub: the host a
  // "Host, then project" copy nests under, or the first owning host in
  // rail order on every row that renders a project's own shape
  // (project-first, flat, and the archived tiers). The
  // builder's no-sources call leaves it absent: that call is for
  // callers with no manifest to read.
  spawnHost?: string;
  // True on the ONE row that renders the project's aggregate facts - the
  // overflow row and the rollup signal/badge - so they read once instead of
  // claiming per-host counts the wire does not carry: every row that
  // renders a project's own shape (flat, project-first, the archived
  // tiers), or the first rows-bearing copy in rail order in
  // host-first. A hostless row (the builder's no-sources call) still reads
  // its aggregate role from that absence.
  canonicalCopy?: boolean;
}

export interface LoadingRailNode extends WidgetTreeNode {
  kind: "loading";
}

/** One configured host as a tree group - the rail's organize-by setting.
 * Hosts are the top groups in "host, then project" mode and a sub-branch
 * inside each project in "project, then host" mode. Carries no rollup
 * of its own: the rows under it keep their own signals, and an honest
 * per-host attention count would need wire support the manifest does not
 * carry. */
export interface HostRailNode extends WidgetTreeNode {
  kind: "host";
  // The manifest's own facts for this host: its display label (the one name
  // the spawn picker shows too) and its display-view online flag.
  host: { id: string; label: string; online: boolean };
  children: RailNode[];
}

export interface OverflowPage {
  projectKey?: string;
  tier?: TreeTier;
  section?: "live" | "needs_you";
  sectionId?: string;
  catalog?: "projects" | "archived_projects" | "test_runs";
  offset: number;
  limit: number;
}

/** A quiet "+N older" note standing for the rows the server capped away
 * (hubcore's maxSidebarSessionsPerTier, 50 per tier). Project overflow rows
 * carry the tier offsets needed to reveal those rows; a section's overflow
 * carries its page descriptor the same way. */
export interface OverflowRailNode extends WidgetTreeNode {
  kind: "overflow";
  count: number;
  pages: OverflowPage[];
  /** An older hub's mixed catalog can continue in Archived. */
  inArchive?: boolean;
  /** Set when this archived row's date folds are all collapsed, so automatic
   * scroll paging pauses until the row is activated explicitly or a fold opens. */
  archiveFoldsCollapsed?: boolean;
  /** The live band whose tier this row pages, set only where the row renders
   * away from that band's fold. Two capped lists can end their rows side by
   * side - the Needs-you band's own page row renders after the bands when
   * none of the tier's loaded rows draws the band, right beside Live's page
   * row - and the count alone would give the two controls the same visible
   * and accessible name. Absent inside the band: its own fold already says
   * which rows the row speaks for. */
  scope?: Band;
}

export function sectionOverflowNode(
  id: string,
  section: "live" | "needs_you",
  remaining: number,
  offset: number,
  limit: number,
  scope?: Band,
): OverflowRailNode[] {
  return overflowNode(id, remaining, [{ section, offset, limit }], scope);
}

export function pinSectionOverflowNode(
  id: string,
  sectionId: string,
  remaining: number,
  offset: number,
  limit: number,
): OverflowRailNode[] {
  return overflowNode(id, remaining, [{ sectionId, offset, limit }]);
}

export function catalogOverflowNode(
  id: string,
  catalog: "projects" | "archived_projects" | "test_runs",
  remaining: number,
  offset: number,
  limit: number,
): OverflowRailNode[] {
  return overflowNode(id, remaining, [{ catalog, offset, limit }]);
}

export type RailNode =
  | SessionRailNode
  | ProjectRailNode
  | HostRailNode
  | BandRailNode
  | ArchiveDateRailNode
  | LoadingRailNode
  | OverflowRailNode;

type ProjectNodeCacheEntry = Readonly<{
  children: RailNode[];
  displayName: string | undefined;
  expanded: boolean;
  // Absent on every variant a host-grouped copy is not (see
  // ProjectRailNode.spawnHost); compared as undefined against those.
  spawnHost?: string;
  canonicalCopy?: boolean;
  value: ProjectRailNode;
}>;
// A session's nodes, one per variant (see toSessionNode): the tier shape and
// the unread verdict, so neither can ever serve the other.
const sessionNodeCache = new WeakMap<object, Map<string, SessionRailNode>>();
type ProjectChildrenEntry = Readonly<{ verdict: string; children: RailNode[] }>;
const projectChildrenCache = new WeakMap<object, WeakMap<IsExpanded, Map<string, ProjectChildrenEntry>>>();
const projectNodeCache = new WeakMap<object, WeakMap<IsExpanded, Map<string, ProjectNodeCacheEntry>>>();

// The rows a given list has hidden. Each caller passes the tiers it actually
// renders: an active project's inline list shows Current+Recent (the archived
// tier is diverted out of it), the archived sub-branch shows only Archived,
// and a hydrated archived project shows all three.
function overflowNode(id: string, count: number, pages: OverflowPage[] = [], scope?: Band): OverflowRailNode[] {
  return count > 0 ? [{ id: `${id}:overflow`, kind: "overflow", count, pages, ...(scope ? { scope } : {}) }] : [];
}

function tierOverflow(p: RailProject, tiers: readonly ("current" | "recent" | "archived")[]): number {
  const field = { current: p.more_current, recent: p.more_recent, archived: p.more_archived };
  return tiers.reduce((sum, t) => sum + (field[t] ?? 0), 0);
}

function tierOverflowPages(p: RailProject, tiers: readonly TreeTier[]): OverflowPage[] {
  const fields = { current: p.more_current, recent: p.more_recent, archived: p.more_archived };
  return tiers.flatMap((tier) => {
    const count = fields[tier] ?? 0;
    if (count <= 0) return [];
    return [
      {
        projectKey: p.key,
        tier,
        ...(tier === "archived" && p.catalog ? { catalog: p.catalog } : {}),
        offset: p.nextOffsets?.[tier] ?? p.sessions.filter((n) => (n.tier ?? "current") === tier).length,
        limit: Math.min(count, 50),
      },
    ];
  });
}

function projectOverflowNode(id: string, p: RailProject, tiers: readonly TreeTier[]): OverflowRailNode[] {
  return overflowNode(id, tierOverflow(p, tiers), tierOverflowPages(p, tiers));
}

function archiveFoldChildren(folds: RailNode[], overflow: OverflowRailNode[]): RailNode[] {
  const dateFolds = folds.filter((node): node is ArchiveDateRailNode => node.kind === "archive-date");
  const collapsed = dateFolds.length > 0 && !dateFolds.some((fold) => fold.expanded);
  return [...folds, ...overflow.map((node) => (collapsed ? { ...node, archiveFoldsCollapsed: true } : node))];
}

// Resolves one node's expanded state: an explicit user toggle (tracked by
// Rail.tsx, keyed by rail node id) wins; anything not yet toggled falls
// back to the given default (a project's own default_expanded wire field,
// or false when there's no natural default). A single function rather than
// exposing the override map's own shape here keeps Rail.tsx free to store
// that map however it likes.
export type IsExpanded = (id: string, defaultExpanded: boolean) => boolean;

/** The IsExpanded Rail.tsx actually uses in production: a plain override
 * map, falling back to each call's own default. Exported so tests (and
 * Rail.tsx) share one implementation of "override wins, else default"
 * instead of two copies drifting apart. */
export function overrideLookup(overrides: ReadonlyMap<string, boolean>): IsExpanded {
  return (id, defaultExpanded) => overrides.get(id) ?? defaultExpanded;
}

/** A session rail row reads its own compact receiver count, never descendants. */
export function activeWatchCount(node: NavigationSessionSummary): number {
  return node.armed_watch_count ?? 0;
}

/** Compact summary totals include retained and armed watches independently. */
export function watchCountLabel(armed: number, total: number): string {
  const label = `${total} watch${total === 1 ? "" : "es"}`;
  return total === armed ? label : `${label} · ${armed} armed`;
}

// One session summary, one leaf row per tier shape and unread verdict. The
// row's identity is the session object plus those variants: an unchanged
// summary and verdict keep their node across renders (RailRow memoizes on node
// identity), a fresh summary or a flipped verdict mints a fresh node so the
// row re-renders. No expansion state: there is nothing under the row to
// expand into.
function toSessionNode(
  n: RailSession,
  crossProjectTier = false,
  unseen = false,
  id: string = n.row_id,
): SessionRailNode {
  const variant = `${id}|${crossProjectTier ? "crossProject" : "nested"}|${unseen ? "unread" : "read"}`;
  let variants = sessionNodeCache.get(n as object);
  if (!variants) {
    variants = new Map();
    sessionNodeCache.set(n as object, variants);
  }
  let node = variants.get(variant);
  if (!node) {
    node = crossProjectTier
      ? { id, kind: "session", session: n, children: [], crossProjectTier: true }
      : { id, kind: "session", session: n, children: [] };
    if (unseen) node.unseen = true;
    variants.set(variant, node);
  }
  return node;
}

// Expansion callbacks are immutable snapshots, so each disclosure state gets
// its own memoized archived tree while unchanged rows retain widget identity.
const archivedSessionNodeCache = new WeakMap<RailSession, WeakMap<IsExpanded, Map<string, SessionRailNode>>>();
function toArchivedSessionNode(session: RailSession, isExpanded: IsExpanded, projectKey: string): SessionRailNode {
  const id = projectRowId(projectKey, session.ref);
  const originals = session.children.filter((child) => child.kind === "fork");
  if (originals.length === 0) return toSessionNode(session, false, false, id);
  let entries = archivedSessionNodeCache.get(session);
  let byProject = entries?.get(isExpanded);
  const cached = byProject?.get(projectKey);
  if (cached) return cached;
  const node: SessionRailNode = {
    id,
    kind: "session",
    session,
    expanded: isExpanded(id, false),
    children: originals.map((child) => toArchivedSessionNode(child, isExpanded, projectKey)),
  };
  if (!entries) {
    entries = new WeakMap();
    archivedSessionNodeCache.set(session, entries);
  }
  if (!byProject) {
    byProject = new Map();
    entries.set(isExpanded, byProject);
  }
  byProject.set(projectKey, node);
  return node;
}

// A Live row is one row whichever section or page supplied its summary: a
// summary's row_id names the resource it came from, so a needs-you row that
// Live's own page later re-supplies would otherwise change identity and be
// torn down in place.
export function liveRowId(ref: string): string {
  return `liverow:${ref}`;
}

// A project row is one row whichever project root or page order supplied its
// summary: an AppWire entity key carries the sort scope (such as
// `/sort/lastActivity`), so switching order while a session's menu or rename
// dialog is open would otherwise change the row's React key and tear down the
// row in place.
export function projectRowId(projectKey: string, ref: string): string {
  return `projectrow:${projectKey}:${ref}`;
}

// A Live row's node, cached per session object and per the facts the band
// adds to it, so an unchanged row keeps its node (and its memoized render)
// while a row that changes class or starts naming its host gets a fresh one.
const liveSessionNodeCache = new WeakMap<object, Map<string, SessionRailNode>>();
export function liveSessionNode(
  session: RailSession,
  state: BoardState,
  band: RailBand,
  unseen: boolean | undefined,
  host?: { label: string; online: boolean },
): SessionRailNode {
  const variant = `${band}|${state}|${unseen === true ? "unread" : "read"}${
    host ? `|${host.online ? "on" : "off"}|${host.label}` : ""
  }`;
  let variants = liveSessionNodeCache.get(session);
  if (!variants) {
    variants = new Map();
    liveSessionNodeCache.set(session, variants);
  }
  let node = variants.get(variant);
  if (!node) {
    node = {
      id: liveRowId(session.ref),
      kind: "session",
      session,
      children: [],
      crossProjectTier: true,
      live: state,
      liveBand: band,
    };
    if (unseen === true) node.unseen = true;
    if (host) node.liveHost = host;
    variants.set(variant, node);
  }
  return node;
}

type BandNodeCacheEntry = Readonly<{ expanded: boolean; children: RailNode[]; value: BandRailNode }>;
const bandNodeCache = new Map<string, BandNodeCacheEntry>();
export function cachedBandNode(id: string, band: RailBand, expanded: boolean, children: RailNode[]): BandRailNode {
  const cached = bandNodeCache.get(id);
  if (
    cached &&
    cached.expanded === expanded &&
    cached.children.length === children.length &&
    cached.children.every((child, index) => child === children[index])
  )
    return cached.value;
  const value: BandRailNode = { id, kind: "band", band, expanded, children };
  bandNodeCache.set(id, { expanded, children, value });
  return value;
}

/** Builds rail nodes for a flat session list - the Pinned tiers, each of
 * which is just TreeNode[] on the wire.
 * Every row this returns is the root of a cross-project tier, so each one
 * carries the crossProjectTier mark: it is how RailRow tells a tier root from
 * a project-nested row. `unreadOf` stamps each row's verdict. */
export function sessionNodes(nodes: readonly RailSession[], unreadOf: RailUnreadOf = nothingUnread): SessionRailNode[] {
  return nodes.map((n) => toSessionNode(n, true, unreadOf(n)));
}

export function pinSectionDisclosureID(sectionID: string): string {
  return `pinsection:${sectionID}`;
}

// The state a row PRESENTS, which is not always the wire state. A row waiting
// on an approval presents as needs-you from any state but a failure: the
// escalation blocks its turn mid-tool, so the wire state stays "active"
// (approvalWaiting). Every per-node attention judgment
// (the row's dot and gloss in RailRow, the badge count, the working count and
// the palette's needs-you dots) reads this one helper, so they can never
// disagree about the same row.
export function displayState(node: Pick<NavigationSessionSummary, "state" | "approval_pending">): string {
  if (approvalWaiting(node.state, node.approval_pending === true)) return "awaiting";
  return node.state;
}

// The state a session row's dot is drawn from. Only attention that waits on a
// person outranks work: a question, an awaited answer, an approval (which
// displayState presents as awaiting), or a restart. A warning shares the amber
// dot family only when it also blocks on a question or awaited answer; the
// wake facts the dot's call sites pass into cadenceStateFor decide the rest:
// live work behind a nonblocking warning keeps the row working, while a mere
// rest with a wake source reads waiting. The row's own jobs and subagent tally
// never promote it here - the shared attention model owns that judgment.
export function effectiveSessionState(session: NavigationSessionSummary): string {
  const presented = displayState(session);
  if (presented === "errored") return "errored";
  const attentionOutranksWork =
    (presented === "awaiting" && (session.ask_pending === true || session.awaiting_answer === true)) ||
    session.approval_pending === true ||
    presented === "restartRequired" ||
    (presented === "warning" && (session.ask_pending === true || session.awaiting_answer === true));
  if (attentionOutranksWork) return presented;
  return session.state === "active" ? "active" : presented;
}

// Namespaced so a project branch's own id can never collide with a
// session's row_id (row_ids are always "<scope>:...", but never start with
// "projectnode:") within the same Tree instance.
// The bit of a project's own working_dir that tells it apart from a
// same-named sibling - the parent directory's basename (two checkouts named
// "frontend" usually differ in which repo holds them, not in the leaf
// directory name itself, which is the name colliding in the first place).
// Falls back to the project's own key when there's no working_dir to read
// (never absent for a real project, but this keeps a synthetic/test project
// from decorating into "undefined").
function distinguishingSegment(p: RailProject): string {
  const dir = p.working_dir;
  if (!dir) return p.key;
  const segments = dir.split("/").filter((s) => s.length > 0);
  if (segments.length === 0) return p.key;
  return segments.length >= 2 ? (segments[segments.length - 2] as string) : (segments[segments.length - 1] as string);
}

/** The host a project's label names when its path does not set it apart: the
 * label of its first owning host, as the host-first grouping shows it, or the
 * project's key when no source names that host. */
function projectHostLabel(p: RailProject, sources: readonly Source[]): string {
  return orderedHosts(ownerHostIds(p.sources, []), sources)[0]?.label ?? p.key;
}

/** The label each project in `projects` should actually render, keyed by
 * project.key: the bare name, except within a same-named group (2+ projects
 * sharing a name), where every member gets the name plus what tells it apart
 * from its siblings - otherwise two different projects render as identical
 * rows. That is its distinguishing path segment or, when the display sources
 * are given and siblings also share that segment (the same path on two
 * hosts holds two different repositories), its host. A caller that passes no
 * sources, or whose rows each sit under a heading that names their host,
 * keeps directory labels. Computed over exactly the list a caller is about
 * to render (a Projects section, an archived stub list, ...), never globally,
 * so a collision in one section can't decorate an unrelated one. */
export function projectDisplayLabels(
  projects: readonly RailProject[],
  sources?: readonly Source[],
): Map<string, string> {
  const byName = new Map<string, RailProject[]>();
  for (const p of projects) {
    const group = byName.get(p.name) ?? [];
    group.push(p);
    byName.set(p.name, group);
  }
  const labels = new Map<string, string>();
  for (const group of byName.values()) {
    if (group.length < 2) {
      for (const p of group) labels.set(p.key, p.name);
      continue;
    }
    const siblingsPerSegment = new Map<string, number>();
    for (const p of group) {
      const segment = distinguishingSegment(p);
      siblingsPerSegment.set(segment, (siblingsPerSegment.get(segment) ?? 0) + 1);
    }
    const suffixes = new Map<string, { segment: string; host?: string }>();
    const rowsPerLabel = new Map<string, number>();
    for (const p of group) {
      const segment = distinguishingSegment(p);
      const host =
        sources !== undefined && (siblingsPerSegment.get(segment) ?? 0) > 1 ? projectHostLabel(p, sources) : undefined;
      suffixes.set(p.key, { segment, host });
      const label = host ?? segment;
      rowsPerLabel.set(label, (rowsPerLabel.get(label) ?? 0) + 1);
    }
    // A host label repeats when one host holds several of the colliding
    // directories, or when a sibling's directory is named like that host; such
    // a row keeps its directory beside its host.
    for (const p of group) {
      const { segment, host } = suffixes.get(p.key) ?? { segment: p.key };
      const apart = host === undefined || rowsPerLabel.get(host) === 1 ? (host ?? segment) : `${segment} on ${host}`;
      labels.set(p.key, `${p.name} (${apart})`);
    }
  }
  return labels;
}

/** Builds rail nodes for the project tier: TreeProject[] on the wire that
 * ship their sessions inline (no lazy load - only archived-project stubs omit
 * sessions; see cmd/evener-hub/web_api_tree.go's apiTreeProject doc
 * comment). Sessions are newest-created first, a running session does not
 * move its row.
 *
 * With sources the rows name their launch host, so a remote-owned
 * project's "+" cannot fall back to this hub
 * whatever the grouping, and a local project's launch always names this
 * hub (a spawn draft left on a remote host cannot survive the click) -
 * every tier in the rail passes its display sources. Without them the row
 * stays hostless - the builder's contract for callers with no manifest
 * to read. */
export function projectNodes(
  projects: readonly RailProject[],
  isExpanded: IsExpanded,
  sources?: readonly Source[],
  unreadOf: RailUnreadOf = nothingUnread,
): ProjectRailNode[] {
  return projectNodesWith(
    projects,
    isExpanded,
    sources ? `active:${sourcesSignature(sources)}` : "active",
    (p, id) => activeChildren(p, id, unreadOf),
    unreadOf,
    sources ? (p) => projectLaunchHost(p, sources) : undefined,
    sources !== undefined,
    sources,
  );
}

/** The shared shape of the flat and project-first builders: one cached node
 * per (project, isExpanded, variant), so switching the rail's grouping keeps
 * each variant's rows referentially stable. `childrenFor` is the single place
 * a variant differs. Host-first's per-host copies (hostProjectCopyNode) do
 * the same cache dance by hand because both their ids and their cache
 * variants vary per host. */
function projectNodesWith(
  projects: readonly RailProject[],
  isExpanded: IsExpanded,
  variant: string,
  childrenFor: (p: RailProject, id: string) => RailNode[],
  unreadOf: RailUnreadOf,
  spawnHostFor?: (p: RailProject) => string | undefined,
  canonicalRow = false,
  sources?: readonly Source[],
): ProjectRailNode[] {
  const labels = projectDisplayLabels(projects, sources);
  return projects.map((p) => {
    const id = projectNodeExpansionKey(p.key);
    const expanded = isExpanded(id, p.default_expanded ?? false);
    const children = projectChildren(p, isExpanded, variant, () => childrenFor(p, id), unreadOf);
    const spawnHost = spawnHostFor?.(p);
    return cachedProjectNode(p, isExpanded, variant, {
      id,
      displayName: labels.get(p.key),
      expanded,
      children,
      ...(spawnHost === undefined ? {} : { spawnHost }),
      ...(canonicalRow ? { canonicalCopy: true } : {}),
    });
  });
}

/** The cached-node dance every project row does: identity is keyed by
 * (project, isExpanded, variant) so unchanged rows keep their object across
 * renders (RailRow memoizes on node identity) while a changed expansion or
 * children list produces a fresh node. */
function cachedProjectNode(
  p: RailProject,
  isExpanded: IsExpanded,
  variant: string,
  fields: {
    id: string;
    displayName: string | undefined;
    expanded: boolean;
    children: RailNode[];
    spawnHost?: string;
    canonicalCopy?: boolean;
  },
): ProjectRailNode {
  const cached = projectNodeCache
    .get(p as object)
    ?.get(isExpanded)
    ?.get(variant);
  if (
    cached &&
    cached.children === fields.children &&
    cached.displayName === fields.displayName &&
    cached.expanded === fields.expanded &&
    cached.spawnHost === fields.spawnHost &&
    cached.canonicalCopy === fields.canonicalCopy
  )
    return cached.value;
  const result: ProjectRailNode = {
    id: fields.id,
    kind: "project",
    project: p,
    resourceError: p.resourceError,
    displayName: fields.displayName,
    expanded: fields.expanded,
    children: fields.children,
    ...(fields.spawnHost === undefined ? {} : { spawnHost: fields.spawnHost }),
    ...(fields.canonicalCopy === true ? { canonicalCopy: true } : {}),
  };
  cacheProjectNode(p, isExpanded, variant, { ...fields, value: result });
  return result;
}

/** True while a project promises rows (session_count > 0) but has shipped
 * none and no page fetch has marked it loaded: its tier renders the loading
 * placeholder rather than an empty branch. */
function projectIsLoading(p: RailProject): boolean {
  return p.sessions.length === 0 && p.loaded !== true && (p.session_count ?? 0) > 0;
}

/** A project's active-tier session rows, newest-created first, each stamped
 * with its unread verdict. `hostId` narrows to one host's rows for the grouped
 * variants. */
function activeSessionNodes(p: RailProject, unreadOf: RailUnreadOf, hostId?: string): SessionRailNode[] {
  return p.sessions
    .filter((n) => !isArchivedTier(n) && (hostId === undefined || n.host_id === hostId))
    .map((n) => toSessionNode(n, false, unreadOf(n), projectRowId(p.key, n.ref)));
}

/** The envelope every active-tier children list shares: the loading
 * placeholder while a project's rows have not loaded, else the variant's
 * own rows followed by the overflow that can reveal more. `id` is the
 * caller's own node id, so a grouped copy's placeholder and overflow rows
 * re-id under the copy and two copies of one project never share a node id.
 * `tiers` picks which hidden-row counts the overflow reports; an empty list
 * renders no overflow at all (a host copy that is not its project's
 * overflow carrier, see hostProjectNodes). */
function activeTierChildren(
  p: RailProject,
  id: string,
  rowsFor: () => RailNode[],
  tiers: readonly TreeTier[] = ["current", "recent"],
): RailNode[] {
  if (projectIsLoading(p)) return [{ id: `${id}:loading`, kind: "loading" as const }];
  return [...rowsFor(), ...projectOverflowNode(id, p, tiers)];
}

/** One project's active-tier session rows (optionally one host's) in the
 * shared envelope above. */
function activeChildren(p: RailProject, id: string, unreadOf: RailUnreadOf, hostId?: string): RailNode[] {
  return activeTierChildren(p, id, () => activeSessionNodes(p, unreadOf, hostId));
}

// Host grouping - the rail's organize-by setting. Three more projections of
// data Rail.tsx already holds: a project's owning `sources`, a session's
// `host_id`, and the manifest's Source rows themselves (label, online). No
// fetching, no new wire fields.

/** The rail's current grouping shape: the pref's two modes, or "flat" while
 * the manifest lists no remote source (today's rail, whatever the pref
 * says). */
export type RailGroupingMode = "flat" | "host-project" | "project-host";

/** The host-grouped id grammar, in one place: the same project renders under
 * ids its flat mode never uses, and the reveal path (revealExpansionIds) has
 * to compute exactly these to reach a row through the grouped shapes. */
export function hostGroupId(hostId: string): string {
  return `host:${hostId}`;
}

function hostProjectCopyId(projectId: string, hostId: string): string {
  return `${projectId}@${hostId}`;
}

function hostBranchId(projectId: string, hostId: string): string {
  return `${projectId}@host:${hostId}`;
}

/** Every host a project's rows can appear under: its owning sources plus any
 * host its loaded sessions name (a project whose summary predates a host
 * still lands where its rows are). A project naming neither is this hub's
 * own. Memoized per project: the host-first top level asks about every
 * project on every render, and project objects keep their identity between
 * data changes. */
const projectHostIdsCache = new WeakMap<
  RailProject,
  { sources: readonly string[] | undefined; sessions: readonly RailSession[]; hosts: string[] }
>();

function projectHostIds(p: RailProject): string[] {
  const cached = projectHostIdsCache.get(p);
  if (cached && cached.sources === p.sources && cached.sessions === p.sessions) return cached.hosts;
  const result = ownerHostIds(p.sources, p.sessions);
  projectHostIdsCache.set(p, { sources: p.sources, sessions: p.sessions, hosts: result });
  return result;
}

/** Host group nodes keyed by their own id, one slot per host: the children
 * are themselves identity-cached (project copies, session nodes), so an
 * element-wise compare lets an unchanged group keep its object across
 * renders (RailRow memoizes on node identity) while any real change - a new
 * row, a toggle, an online flip - produces a fresh node. */
type HostNodeCacheEntry = Readonly<{
  host: HostRailNode["host"];
  expanded: boolean;
  children: RailNode[];
  value: HostRailNode;
}>;

const hostNodeCache = new Map<string, HostNodeCacheEntry>();

function cachedHostNode(id: string, host: HostRailNode["host"], expanded: boolean, children: RailNode[]): HostRailNode {
  const cached = hostNodeCache.get(id);
  if (
    cached &&
    cached.host.id === host.id &&
    cached.host.label === host.label &&
    cached.host.online === host.online &&
    cached.expanded === expanded &&
    cached.children.length === children.length &&
    cached.children.every((child, index) => child === children[index])
  )
    return cached.value;
  const value: HostRailNode = { id, kind: "host", host, expanded, children };
  hostNodeCache.set(id, { host, expanded, children, value });
  return value;
}

/** "Host, then project": one top-level host group per host in play (a host
 * owning nothing renders nothing), each holding a copy of every project
 * owned on that host. A copy is never dropped for having no loaded rows:
 * the project's hidden rows can still be that host's, and revealed rows
 * land under the host they name. The project's overflow row renders once,
 * on the first copy in rail order that has loaded rows (the canonical copy
 * below), so the project-wide count does not claim "+N" under every host. Copy ids suffix
 * the host so two copies of one project never share expand state or
 * overflow row ids. */
export function hostProjectNodes(
  projects: readonly RailProject[],
  sources: readonly Source[],
  isExpanded: IsExpanded,
  unreadOf: RailUnreadOf = nothingUnread,
): HostRailNode[] {
  // A copy sits under its host's heading, which already names the host, so
  // copies keep directory labels rather than repeating or misattributing one.
  const labels = projectDisplayLabels(projects);
  const projectsByHost = new Map<string, RailProject[]>();
  // The host whose copy carries the project-level overflow: the FIRST in
  // the rail order the copies render in that has loaded active rows. The
  // overflow's count and pages are the project's own, so it must read once
  // instead of claiming "+N older" under every host that owns the project -
  // and anchoring it to a host with no rows would park it inside an empty
  // group, where collapsing the group hides the project's only "+N older".
  // A project no loaded row names yet keeps the first ordered host, so the
  // anchor cannot flip copy-to-copy while rows stream in.
  const overflowHost = new Map<RailProject, string>();
  for (const p of projects) {
    overflowHost.set(
      p,
      canonicalHostId(
        projectHostIds(p),
        p.sessions.filter((n) => !isArchivedTier(n)),
        sources,
      ),
    );
    for (const hostId of projectHostIds(p)) {
      const owned = projectsByHost.get(hostId) ?? [];
      owned.push(p);
      projectsByHost.set(hostId, owned);
    }
  }
  return orderedHosts(projectsByHost.keys(), sources).map(({ id: hostId, label, online }): HostRailNode => {
    const id = hostGroupId(hostId);
    return cachedHostNode(
      id,
      { id: hostId, label, online },
      isExpanded(id, true),
      (projectsByHost.get(hostId) ?? []).map((p) =>
        hostProjectCopyNode(p, hostId, labels.get(p.key), isExpanded, overflowHost.get(p) === hostId, unreadOf),
      ),
    );
  });
}

/** One project's copy under one host (see hostProjectNodes).
 * `carryProjectOverflow` names the one copy that renders the project-level
 * overflow; the rest keep only their own rows and the loading placeholder. */
function hostProjectCopyNode(
  p: RailProject,
  hostId: string,
  displayName: string | undefined,
  isExpanded: IsExpanded,
  carryProjectOverflow: boolean,
  unreadOf: RailUnreadOf,
): ProjectRailNode {
  // The carry decision rides the variant: it is derived from the live host
  // order (see hostProjectNodes), so the same copy must not reuse children
  // cached under the other decision when that order changes.
  const variant = `host:${hostId}:${carryProjectOverflow ? "overflow" : "rows"}`;
  const id = hostProjectCopyId(projectNodeExpansionKey(p.key), hostId);
  const expanded = isExpanded(id, p.default_expanded ?? false);
  const children = projectChildren(
    p,
    isExpanded,
    variant,
    () =>
      carryProjectOverflow
        ? activeChildren(p, id, unreadOf, hostId)
        : activeTierChildren(p, id, () => activeSessionNodes(p, unreadOf, hostId), []),
    unreadOf,
  );
  return cachedProjectNode(p, isExpanded, variant, {
    id,
    displayName,
    expanded,
    children,
    spawnHost: hostId,
    canonicalCopy: carryProjectOverflow,
  });
}

/** "Project, then host": project rows stay as they are today, but a loaded
 * project's sessions group under per-host branches inside it. A branch with
 * no loaded rows does not render: the project's own overflow row still sits
 * at the project level and can reveal those rows, so there is no second
 * copy guarding them (that is host-first's job). An unloaded project keeps
 * its loading placeholder. */
export function projectNodesWithHostBranches(
  projects: readonly RailProject[],
  sources: readonly Source[],
  isExpanded: IsExpanded,
  unreadOf: RailUnreadOf = nothingUnread,
): ProjectRailNode[] {
  return projectNodesWith(
    projects,
    isExpanded,
    `host-branches:${sourcesSignature(sources)}`,
    (p, id) => activeTierChildren(p, id, () => hostBranchNodes(p, id, sources, isExpanded, unreadOf)),
    unreadOf,
    (p) => projectLaunchHost(p, sources),
    // The project row is the project's ONE aggregate row in this mode -
    // rollup and overflow still read here, whatever rows its branches hold.
    true,
    sources,
  );
}

/** The host a project row's launch targets when no copy names one: the first
 * host in rail order among the project's owners (this hub orders first).
 * Naming it keeps a remote-owned working_dir from silently launching on this
 * hub through the draft's remembered source, and lets useHostLaunchable hide
 * the affordance while that host is offline - the same contract the
 * host-first copies already follow. Flat mode resolves it too: the
 * call passes the display sources, so a local project names this hub
 * and a remote-owned one names its host. */
function projectLaunchHost(p: RailProject, sources: readonly Source[]): string | undefined {
  return orderedHosts(projectHostIds(p), sources)[0]?.id;
}

// A manifest update swaps the sources ARRAY identity while the project
// objects keep theirs, and the branches embed host facts (label, online)
// read from that array - so the children cache must key on the facts too,
// or the branches keep stale facts until the project object itself changes.
// The signature is exactly the content the branches embed (ids, labels,
// online flags, in array order - which orders the branches): an unchanged
// revalidation reuses the built children, a change mints a fresh variant.
// Content-keyed, not identity-keyed - identity would grow a new cache
// entry per revalidation with nothing ever evicting the old ones.
function sourcesSignature(sources: readonly Source[]): string {
  return JSON.stringify(sources.map((source) => [source.id, source.label, source.online]));
}

/** The per-host branches inside one loaded project (see
 * projectNodesWithHostBranches), in the host order every grouped tier uses.
 * A branch holds only that host's loaded rows and starts collapsed; its
 * identity rides the project's cached children, so it needs no cache of its
 * own. Branches render only while the loaded rows themselves span hosts -
 * a project whose rows sit on
 * one host keeps today's flat children, so a lone "this host" branch cannot
 * bury every session one expansion deeper for no grouping gained. */
function hostBranchNodes(
  p: RailProject,
  projectId: string,
  sources: readonly Source[],
  isExpanded: IsExpanded,
  unreadOf: RailUnreadOf,
): RailNode[] {
  const branches = orderedHosts(projectHostIds(p), sources).flatMap(({ id: hostId, label, online }): HostRailNode[] => {
    const rows = activeSessionNodes(p, unreadOf, hostId);
    if (rows.length === 0) return [];
    const id = hostBranchId(projectId, hostId);
    return [{ id, kind: "host", host: { id: hostId, label, online }, expanded: isExpanded(id, false), children: rows }];
  });
  if (branches.length <= 1) return activeSessionNodes(p, unreadOf);
  return branches;
}

/** The expansion chain, outermost first, a deep-link reveal must walk to
 * expose the row `ref` renders at: the project's own node in flat mode, the
 * owning host group then the project's copy in "Host, then project", the
 * project then its per-host branch in "Project, then host", and the Live band
 * that holds a row no loaded project does (`liveFoldOf`, the rail's
 * liveBandFoldOf). Only TOP-LEVEL rows can be
 * found in the primary lists. Archived fork originals are found recursively
 * through their continuation and each original's disclosure; activity children
 * instead resolve through location to their carrier. An archived-tier row
 * routes to its project's archived-group fold instead - the one tier no
 * grouping mode rewrites - unless `options.rowsUnderProjectNode` says these
 * projects render every row under the project's own node (whole-archived
 * projects do; see archivedProjectNodes). Empty when nothing loaded holds the ref
 * yet - the reveal's location-lookup path owns that case. Callers expand
 * one id per pass and re-run, so reaching the end of the chain means every
 * fold it needs is already open. */
export function revealExpansionIds(
  projects: readonly RailProject[],
  liveFoldOf: (ref: string) => string | undefined,
  ref: string,
  mode: RailGroupingMode,
  options?: { rowsUnderProjectNode?: boolean; now?: number; weekStartsOn?: number },
): string[] {
  const now = options?.now ?? Date.now();
  const weekStartsOn = options?.weekStartsOn;
  for (const p of projects) {
    const pathToRef = (row: RailSession): [RailSession, ...RailSession[]] | undefined => {
      if (row.ref === ref) return [row];
      if (!isArchivedTier(row)) return undefined;
      for (const child of row.children) {
        if (child.kind !== "fork") continue;
        const path = pathToRef(child);
        if (path) return [row, ...path];
      }
      return undefined;
    };
    const path = p.sessions.map(pathToRef).find((path) => path !== undefined);
    if (!path) continue;
    const carrier = path[0];
    const originalFolds = path.slice(0, -1).map((row) => projectRowId(p.key, row.ref));
    const carrierDateFold = (containerId: string) =>
      archiveDateFoldId(containerId, archiveDateBucket(archivedSessionAnchor(carrier), now, weekStartsOn));
    // An archived-tier row renders in the Archived sessions section's
    // archived-group fold (archivedSessionGroups), never under the flat or
    // grouped project branch, whatever mode the rail is in - unless these
    // projects render every row under their own node (whole-archived
    // projects do; see archivedProjectNodes). Both shapes group archived rows
    // under a calendar fold, which the reveal opens on the way to the row.
    if (!options?.rowsUnderProjectNode && isArchivedTier(carrier)) {
      const groupId = archivedGroupId(p.key);
      return [groupId, carrierDateFold(groupId), ...originalFolds];
    }
    const id = projectNodeExpansionKey(p.key);
    if (options?.rowsUnderProjectNode) return [id, carrierDateFold(id), ...originalFolds];
    const carrierHost = carrier.host_id;
    if (mode === "host-project") return [hostGroupId(carrierHost), hostProjectCopyId(id, carrierHost)];
    if (mode === "project-host") {
      // Branches render only while the project's loaded rows span hosts
      // (hostBranchNodes draws the same line), so a single-host chain stops
      // at the project fold instead of naming a fold that does not exist.
      const rowsHosts = new Set(p.sessions.filter((n) => !isArchivedTier(n)).map((n) => n.host_id));
      return rowsHosts.size > 1 ? [id, hostBranchId(id, carrierHost)] : [id];
    }
    return [id, ...originalFolds];
  }
  const liveFold = liveFoldOf(ref);
  return liveFold === undefined ? [] : [liveFold];
}

/** The expansion ids that mean "this project's rows are in view" under the
 * current grouping: the project's own node, plus - in host-first mode - one
 * id per host copy. Rail's lazy-load effect loads whichever project has any
 * of these expanded, so expanding a copy of an unloaded project fetches its
 * rows instead of sticking on the loading placeholder forever. */
export function projectLoadExpansionKeys(p: RailProject, mode: RailGroupingMode): string[] {
  const id = projectNodeExpansionKey(p.key);
  if (mode !== "host-project") return [id];
  return [id, ...projectHostIds(p).map((hostId) => hostProjectCopyId(id, hostId))];
}

function projectChildren(
  project: RailProject,
  isExpanded: IsExpanded,
  variant: string,
  build: () => RailNode[],
  unreadOf: RailUnreadOf = nothingUnread,
): RailNode[] {
  // The verdicts ride the cache: a read mark that flips one of the project's
  // rows rebuilds its children, while an unchanged verdict keeps the array -
  // and the project node above it - referentially stable.
  const verdict = unreadToken(project.sessions, unreadOf);
  const cached = projectChildrenCache
    .get(project as object)
    ?.get(isExpanded)
    ?.get(variant);
  if (cached && cached.verdict === verdict) return cached.children;
  const children = build();
  let byLookup = projectChildrenCache.get(project as object);
  if (!byLookup) {
    byLookup = new WeakMap();
    projectChildrenCache.set(project as object, byLookup);
  }
  let byVariant = byLookup.get(isExpanded);
  if (!byVariant) {
    byVariant = new Map();
    byLookup.set(isExpanded, byVariant);
  }
  byVariant.set(variant, { verdict, children });
  return children;
}

// The unread verdicts among a project's rows, as a cache token: children keyed
// on it rebuild exactly when one of their rows' verdicts flips.
function unreadToken(sessions: readonly RailSession[], unreadOf: RailUnreadOf): string {
  return JSON.stringify(sessions.filter((session) => unreadOf(session)).map((session) => session.ref));
}

function cacheProjectNode(
  project: RailProject,
  isExpanded: IsExpanded,
  variant: string,
  entry: ProjectNodeCacheEntry,
): void {
  let byLookup = projectNodeCache.get(project as object);
  if (!byLookup) {
    byLookup = new WeakMap();
    projectNodeCache.set(project as object, byLookup);
  }
  let byVariant = byLookup.get(isExpanded);
  if (!byVariant) {
    byVariant = new Map();
    byLookup.set(isExpanded, byVariant);
  }
  byVariant.set(variant, entry);
}

// A session the server put in the archived tier. `tier` is the only archived
// signal on a session (see RailRow's own note: there is no boolean), and it is
// decision-driven, not merely age-driven, when an explicit archive decision
// exists - see hubcore.classifySession.
function isArchivedTier(n: RailSession): boolean {
  return n.tier === "archived";
}

// Namespaced apart from projectNodeExpansionKey on purpose: the SAME project renders
// twice when it has both live and archived sessions - once in Projects, once
// as a sub-branch here - and two Tree branches sharing an id would share
// expand state.
function archivedGroupId(key: string): string {
  return `archivedgroup:${key}`;
}

/** The expansion id of one calendar fold inside an archived project/group. */
export function archiveDateFoldId(containerId: string, bucket: ArchiveDateBucket): string {
  return `${containerId}:date:${bucket}`;
}

/** Groups one project's archived rows into its non-empty calendar folds, in
 * the fixed bucket order. Each fold starts expanded; forks stay nested under
 * their session rows. */
function archiveDateNodes(
  sessions: readonly RailSession[],
  containerId: string,
  projectKey: string,
  isExpanded: IsExpanded,
  now: number,
  weekStartsOn?: number,
): RailNode[] {
  const byBucket = new Map<ArchiveDateBucket, RailSession[]>();
  for (const session of sessions) {
    const bucket = archiveDateBucket(archivedSessionAnchor(session), now, weekStartsOn);
    const rows = byBucket.get(bucket);
    if (rows) rows.push(session);
    else byBucket.set(bucket, [session]);
  }
  return ARCHIVE_DATE_BUCKETS.flatMap((bucket): RailNode[] => {
    const rows = byBucket.get(bucket);
    if (!rows || rows.length === 0) return [];
    const id = archiveDateFoldId(containerId, bucket);
    return [
      {
        id,
        kind: "archive-date",
        bucket,
        expanded: isExpanded(id, true),
        children: rows.map((session) => toArchivedSessionNode(session, isExpanded, projectKey)),
      },
    ];
  });
}

/** For each project (active or test-run) holding archived-tier sessions, one
 * branch under the project's own name revealing just those. They already ride
 * the active project's loaded root - unlike whole archived projects, which
 * ship as stubs (archivedProjectNodes) - so nothing here lazy-loads.
 *
 * Carries the REAL project object, so the row's menu acts on the project
 * itself rather than on a synthetic stand-in. */
export function archivedSessionGroups(
  projects: readonly RailProject[],
  isExpanded: IsExpanded,
  sources: readonly Source[],
  now: number = Date.now(),
  weekStartsOn?: number,
): ProjectRailNode[] {
  const labels = projectDisplayLabels(projects, sources);
  const groups: ProjectRailNode[] = [];
  const dayKey = archiveDateDayKey(now);
  for (const p of projects) {
    const archived = p.sessions.filter(isArchivedTier);
    if (archived.length === 0) continue;
    const id = archivedGroupId(p.key);
    const displayName = labels.get(p.key);
    const expanded = isExpanded(id, false);
    const spawnHost = projectLaunchHost(p, sources);
    const children = projectChildren(p, isExpanded, `archived-group:${dayKey}`, () =>
      archiveFoldChildren(
        archiveDateNodes(archived, id, p.key, isExpanded, now, weekStartsOn),
        projectOverflowNode(id, p, ["archived"]),
      ),
    );
    // The launch host rides the node cache's key, so a manifest that
    // reorders or renames sources rebuilds the row instead of serving a
    // stale host (the same reason host-branches' variant carries a
    // sources signature).
    const variant = `archived-group:${sourcesSignature(sources)}:${dayKey}`;
    const cached = projectNodeCache
      .get(p as object)
      ?.get(isExpanded)
      ?.get(variant);
    if (
      cached &&
      cached.children === children &&
      cached.displayName === displayName &&
      cached.expanded === expanded &&
      cached.spawnHost === spawnHost &&
      cached.canonicalCopy === true
    ) {
      groups.push(cached.value);
      continue;
    }
    const result: ProjectRailNode = {
      id,
      kind: "project",
      project: p,
      resourceError: p.resourceError,
      displayName,
      expanded,
      children,
      spawnHost,
      canonicalCopy: true,
    };
    cacheProjectNode(p, isExpanded, variant, {
      children,
      displayName,
      expanded,
      spawnHost,
      canonicalCopy: true,
      value: result,
    });
    groups.push(result);
  }
  return groups;
}

/** How many sessions the "Archived sessions" section stands for: every whole
 * archived project's own rows, plus the archived-tier sessions still living
 * inside active projects. A stub's session_count is authoritative; a
 * hydrated detail has capped rows plus pagination overflow to account for. */
function archivedProjectSessionCount(p: RailProject): number {
  if (p.sessions.length > 0) return p.sessions.length + tierOverflow(p, ["current", "recent", "archived"]);
  if (p.session_count !== undefined) return p.session_count;
  return p.sessions.length + tierOverflow(p, ["current", "recent", "archived"]);
}

export function archivedCount(archivedProjects: readonly RailProject[], otherProjects: readonly RailProject[]): number {
  const whole = archivedProjects.reduce((sum, p) => sum + archivedProjectSessionCount(p), 0);
  return otherProjects.reduce(
    (sum, p) => sum + p.sessions.filter(isArchivedTier).length + (p.more_archived ?? 0),
    whole,
  );
}

/** Builds rail nodes for the Archived tier. An archived project's sessions
 * ship as a stub (session_count only, sessions omitted) until
 * navigationStore.loadProject(key) hydrates it into its resource state - the
 * rail triggers that on first expand. Until it resolves, a project with a
 * nonzero session_count still gets a single LoadingRailNode child so it
 * renders a chevron and can be expanded at all; a genuinely empty project
 * gets no children.
 *
 * Ignores default_expanded (unlike projectNodes): every archived project
 * starts collapsed regardless of what the wire says, so simply opening the
 * Archived disclosure never fires N lazy-load fetches at once for whichever
 * projects happened to look "active" server-side. */
export function archivedProjectNodes(
  projects: readonly RailProject[],
  projectDetails: ReadonlyMap<string, RailProject>,
  isExpanded: IsExpanded,
  sources: readonly Source[],
  now: number = Date.now(),
  weekStartsOn?: number,
): ProjectRailNode[] {
  const labels = projectDisplayLabels(projects, sources);
  const dayKey = archiveDateDayKey(now);
  return projects.map((p) => {
    const id = projectNodeExpansionKey(p.key);
    const detail = projectDetails.get(p.key);
    let children: RailNode[];
    if (detail) {
      // The hydrated detail is the authority on both the rows and what was
      // capped away from them - the stub carried neither.
      children = projectChildren(detail, isExpanded, `archived-detail:${dayKey}`, () =>
        archiveFoldChildren(
          archiveDateNodes(detail.sessions, id, detail.key, isExpanded, now, weekStartsOn),
          projectOverflowNode(id, detail, ["current", "recent", "archived"]),
        ),
      );
    } else if ((p.session_count ?? 0) > 0) {
      children = projectChildren(p, isExpanded, "archived-loading", () => [{ id: `${id}:loading`, kind: "loading" }]);
    } else {
      children = projectChildren(p, isExpanded, "archived-empty", () => []);
    }
    const displayName = labels.get(p.key);
    const expanded = isExpanded(id, false);
    const spawnHost = projectLaunchHost(p, sources);
    const variant = `archived-project:${sourcesSignature(sources)}:${dayKey}`;
    const cached = projectNodeCache
      .get(p as object)
      ?.get(isExpanded)
      ?.get(variant);
    if (
      cached &&
      cached.children === children &&
      cached.displayName === displayName &&
      cached.expanded === expanded &&
      cached.spawnHost === spawnHost &&
      cached.canonicalCopy === true
    )
      return cached.value;
    const result: ProjectRailNode = {
      id,
      kind: "project",
      project: p,
      displayName,
      expanded,
      children,
      spawnHost,
      canonicalCopy: true,
    };
    cacheProjectNode(p, isExpanded, variant, {
      children,
      displayName,
      expanded,
      spawnHost,
      canonicalCopy: true,
      value: result,
    });
    return result;
  });
}

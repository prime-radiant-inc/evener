// The selected session's subtree delegates: active branches stay visible and
// nested under their parent, while settled runs fold into one bottom
// disclosure grouped by parent. Visible page boundaries add demand to the
// shared owner without acquiring another reader or retry loop.

import {
  activityNodeID,
  isDisclosureOpenIn,
  resolveDelegateParents,
  type SessionDelegate,
} from "@evener/appwire-client";
import { Fragment, type ReactNode, useEffect, useMemo, useRef } from "react";
import { openTranscript } from "../../panes/session/transcript/openTranscript";
import { enterAgentCascade } from "../../panes/zoom/actions";
import { useSessionActivity } from "../../stores/sessionActivity";
import { Chevron, Disclosure, IconButton } from "../../widgets";
import { isDisclosureOpen, setDisclosureOpen, useDisclosureSnapshot } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { isMobileViewport } from "../useIsMobile";
import { ActivityCollectionGate } from "./ActivityCollectionGate";
import { useActivityScrollProgress } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import { AgentRow, delegateRowName } from "./activityRows";
import type { ActivityTabBodyProps } from "./activityTabs";

const CLASS = {
  stack: requireClass(styles.stack, "activitybar.module.css", "stack"),
  childBranch: requireClass(styles.childBranch, "activitybar.module.css", "childBranch"),
};

const MAX_VISUAL_DEPTH = 3;
const EMPTY_ROWS: readonly SessionDelegate[] = [];

interface DelegateTreeNode {
  id: string;
  sub: SessionDelegate;
  children: DelegateTreeNode[];
  chain: readonly SessionDelegate[];
  hasActive: boolean;
  hasSettled: boolean;
  settledCount: number;
}

function buildDelegateTree(rows: readonly SessionDelegate[], rootRefs: readonly string[]) {
  const { parentOf, cyclic } = resolveDelegateParents(rows, rootRefs);
  const nodeByRow = new Map<SessionDelegate, DelegateTreeNode>();
  let activeCount = 0;
  for (const row of rows) {
    if (!row.terminal) activeCount++;
    nodeByRow.set(row, {
      id: activityNodeID({ ...row, kind: "delegate" }),
      sub: row,
      children: [],
      chain: [],
      hasActive: !row.terminal,
      hasSettled: row.terminal === true,
      settledCount: 0,
    });
  }
  const roots: DelegateTreeNode[] = [];
  for (const node of nodeByRow.values()) {
    const parent = !cyclic.has(node.sub) ? parentOf.get(node.sub) : undefined;
    const parentNode = parent ? nodeByRow.get(parent) : undefined;
    if (parentNode) parentNode.children.push(node);
    else roots.push(node);
  }
  const finalize = (node: DelegateTreeNode, ancestors: readonly SessionDelegate[]): void => {
    node.chain = [...ancestors, node.sub];
    for (const child of node.children) {
      finalize(child, node.chain);
      if (child.hasActive) node.hasActive = true;
      if (child.hasSettled) node.hasSettled = true;
      node.settledCount += (child.sub.terminal ? 1 : 0) + child.settledCount;
    }
  };
  for (const root of roots) finalize(root, []);
  const activeRoots = roots.filter((node) => node.hasActive);
  return {
    activeRoots,
    settledRoots: roots.filter((node) => node.hasSettled),
    activeCount,
    anchored: activeRoots.every((node) => rootRefs.includes(node.sub.ownerRef)),
  };
}

function branchFoldID(foldPrefix: string, node: DelegateTreeNode): string {
  return `${foldPrefix}\0branch\0${node.id}`;
}

function visibleChildrenOf(node: DelegateTreeNode, mode: "active" | "inactive"): DelegateTreeNode[] {
  return node.children.filter((child) => (mode === "active" ? child.hasActive : child.hasSettled));
}

function countVisibleActiveRows(
  node: DelegateTreeNode,
  foldPrefix: string,
  defaultExpanded: boolean,
  isOpen: (id: string, fallback: boolean) => boolean,
): number {
  if (!isOpen(branchFoldID(foldPrefix, node), defaultExpanded)) return 0;
  let count = 0;
  for (const child of visibleChildrenOf(node, "active")) {
    if (!child.sub.terminal) count += 1;
    count += countVisibleActiveRows(child, foldPrefix, defaultExpanded, isOpen);
  }
  return count;
}

function branchClass(depth: number): string | undefined {
  return depth < MAX_VISUAL_DEPTH ? CLASS.childBranch : undefined;
}

function branchToggle(name: string, expanded: boolean, onToggle: () => void): ReactNode {
  return (
    <IconButton
      size="xs"
      variant="quiet"
      label={expanded ? `Collapse ${name}` : `Expand ${name}`}
      aria-expanded={expanded}
      onClick={onToggle}
      icon={<Chevron direction={expanded ? "down" : "right"} size={12} />}
    />
  );
}

function AgentBranch({
  node,
  foldPrefix,
  defaultExpanded,
  revealedInactive,
  revealedBranches,
  mode,
  depth,
  now,
  onDrill,
}: {
  node: DelegateTreeNode;
  foldPrefix: string;
  defaultExpanded: boolean;
  revealedInactive: Set<string>;
  revealedBranches: ReadonlySet<string>;
  mode: "active" | "inactive";
  depth: number;
  now: number;
  onDrill: (sub: SessionDelegate, chain: readonly SessionDelegate[]) => void;
}) {
  const foldKey = branchFoldID(foldPrefix, node);
  const visibleChildren = visibleChildrenOf(node, mode);
  // A settled row the reader could already see must not fold away when a later
  // page delivers its ancestors.
  const expanded = isDisclosureOpen(foldKey, defaultExpanded || revealedBranches.has(node.id));
  useEffect(() => {
    if (mode === "inactive") revealedInactive.add(node.id);
  }, [mode, node.id, revealedInactive]);
  const hasChildren = visibleChildren.length > 0;
  // Group headers fold their children into a disclosure of their own, so only a
  // row path needs the visible-row count behind omitSubagentWait.
  const showsChildren = mode === "active" && hasChildren && expanded && !node.sub.terminal;
  const visibleActiveRows = useDisclosureSnapshot((state) =>
    showsChildren
      ? countVisibleActiveRows(node, foldPrefix, defaultExpanded, (id, fallback) =>
          isDisclosureOpenIn(state, id, fallback),
        )
      : 0,
  );
  const name = delegateRowName(node.sub);
  const renderedChildren = visibleChildren.map((child) => (
    <AgentBranch
      key={child.id}
      node={child}
      foldPrefix={foldPrefix}
      defaultExpanded={defaultExpanded}
      revealedInactive={revealedInactive}
      revealedBranches={revealedBranches}
      mode={mode}
      depth={depth + 1}
      now={now}
      onDrill={onDrill}
    />
  ));
  const indentClass = branchClass(depth);
  if (mode === "inactive" && !node.sub.terminal) {
    if (!hasChildren) return null;
    return (
      <Disclosure
        open={expanded}
        onOpenChange={(next) => setDisclosureOpen(foldKey, next)}
        summary={<span>{`${name} (${node.settledCount})`}</span>}
      >
        <div className={indentClass ?? CLASS.stack}>{renderedChildren}</div>
      </Disclosure>
    );
  }
  // A settled run that still holds open descendants stays in the active tree as
  // a group header only: its one selectable row and scroll anchor live in the
  // inactive history fold, so no settled run is selectable in two places.
  if (mode === "active" && node.sub.terminal) {
    if (!hasChildren) return null;
    return (
      <Disclosure id={foldKey} defaultOpen={defaultExpanded} summary={<span>{name}</span>}>
        <div className={indentClass ?? CLASS.stack}>{renderedChildren}</div>
      </Disclosure>
    );
  }
  return (
    <Fragment>
      <AgentRow
        sub={node.sub}
        anchorId={node.id}
        now={now}
        omitSubagentWait={showsChildren && visibleActiveRows >= (node.sub.runningSubagentCount ?? 0)}
        trailingAction={
          hasChildren ? branchToggle(name, expanded, () => setDisclosureOpen(foldKey, !expanded)) : undefined
        }
        onDrill={() => onDrill(node.sub, node.chain)}
      />
      {hasChildren && expanded ? (
        indentClass ? (
          <div className={indentClass}>{renderedChildren}</div>
        ) : (
          renderedChildren
        )
      ) : null}
    </Fragment>
  );
}

function drill(sub: SessionDelegate, chain: readonly SessionDelegate[] = [sub], scopeRef?: string): void {
  if (isMobileViewport()) openTranscript(sub.childRef, sub.ownerRef);
  else enterAgentCascade(chain, undefined, scopeRef);
}

function drillInto(scopeRef: string): (sub: SessionDelegate, chain?: readonly SessionDelegate[]) => void {
  return (sub, chain) => drill(sub, chain, scopeRef);
}

export function AgentsTab({ scope, now, onDrill }: ActivityTabBodyProps) {
  const handleDrill = onDrill ?? drillInto(scope.leaf.ref);
  const foldID = `${scope.leaf.ref}\0inactive-delegates`;
  const historyOpen = useDisclosureSnapshot((state) => isDisclosureOpenIn(state, foldID, false));
  const activeBranchPrefix = `${scope.leaf.ref}\0active`;
  // Rows already rendered in the inactive tree, for this mounted tab.
  const revealedInactive = useRef(new Set<string>()).current;
  const { snapshot, loadMore } = useSessionActivity(scope.leaf.ref, "subtree", "delegates");
  const delegates = snapshot?.delegates;
  const activity = snapshot?.summary;
  const summary = activity?.delegates;
  const inactiveTotal = summary?.known ? summary.total - summary.active : null;
  const rows = delegates?.rows ?? EMPTY_ROWS;
  const contextRef = snapshot?.context?.ref;
  const { activeRoots, settledRoots, activeCount, anchored } = useMemo(
    () => buildDelegateTree(rows, contextRef ? [contextRef, scope.leaf.ref] : [scope.leaf.ref]),
    [rows, contextRef, scope.leaf.ref],
  );
  // An older run can resume without changing the count. Its settled parents
  // can fall beyond the active prefix. Keep paging until both are covered.
  const historyOnly =
    delegates?.hasMore &&
    inactiveTotal !== null &&
    inactiveTotal > 0 &&
    activity?.activeDelegatePrefix !== undefined &&
    activity.context.sessionId === delegates.context?.sessionId &&
    activity.context.epoch === delegates.context.epoch &&
    rows.length >= activity.activeDelegatePrefix &&
    activeCount === summary?.active &&
    anchored;
  const collection = historyOnly && !historyOpen ? { ...delegates, hasMore: false } : delegates;
  // Inactive branches whose subtree holds a row the reader has already seen.
  // Rolled up the tree, so one page that delivers several ancestors at once
  // still leaves the revealed row in view.
  const revealedBranches = new Set<string>();
  const markRevealedBranches = (node: DelegateTreeNode): boolean => {
    let revealed = false;
    for (const child of visibleChildrenOf(node, "inactive")) {
      if (markRevealedBranches(child) || revealedInactive.has(child.id)) revealed = true;
    }
    if (revealed) revealedBranches.add(node.id);
    return revealed;
  };
  for (const root of settledRoots) markRevealedBranches(root);
  const scrollIds = useMemo(() => rows.map((sub) => activityNodeID({ ...sub, kind: "delegate" })), [rows]);
  useActivityScrollProgress(scrollIds, collection?.complete ?? false, collection?.hasMore ?? false);
  return (
    <ActivityCollectionGate noun="subagents" collection={collection} summary={summary} loadMore={loadMore}>
      {activeRoots.map((node) => (
        <AgentBranch
          key={node.id}
          node={node}
          foldPrefix={activeBranchPrefix}
          defaultExpanded={true}
          revealedInactive={revealedInactive}
          revealedBranches={revealedBranches}
          mode="active"
          depth={0}
          now={now}
          onDrill={handleDrill}
        />
      ))}
      {settledRoots.length > 0 || historyOnly ? (
        <Disclosure
          id={foldID}
          summary={
            <span>
              {inactiveTotal === null
                ? "Inactive subagents"
                : `${inactiveTotal} inactive ${inactiveTotal === 1 ? "subagent" : "subagents"}`}
            </span>
          }
        >
          <div className={CLASS.stack}>
            {settledRoots.map((node) => (
              <AgentBranch
                key={node.id}
                node={node}
                foldPrefix={foldID}
                defaultExpanded={false}
                revealedInactive={revealedInactive}
                revealedBranches={revealedBranches}
                mode="inactive"
                depth={0}
                now={now}
                onDrill={handleDrill}
              />
            ))}
          </div>
        </Disclosure>
      ) : null}
    </ActivityCollectionGate>
  );
}

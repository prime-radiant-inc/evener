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
import { Fragment, type KeyboardEvent, type ReactNode, useEffect, useLayoutEffect, useMemo, useRef } from "react";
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
import { activitySidebarStore } from "./activitySidebarStore";
import type { ActivityTabBodyProps } from "./activityTabs";
import treeStyles from "./agents.module.css";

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
    nodeByRow,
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
  return depth < MAX_VISUAL_DEPTH ? `${CLASS.childBranch} ${treeStyles.branch}` : undefined;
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

function findCurrent(nodes: readonly DelegateTreeNode[], ref: string, mode: "active" | "inactive"): string | undefined {
  for (const node of nodes) {
    if (node.sub.childRef === ref && !!node.sub.terminal === (mode === "inactive")) return delegateRowName(node.sub);
    const nested = findCurrent(visibleChildrenOf(node, mode), ref, mode);
    if (nested) return nested;
  }
}

function AgentBranch({
  node,
  currentAgent,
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
  currentAgent?: string | null;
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
  const parent = node.chain[depth - 1];
  const renderedChildren = visibleChildren.map((child) => (
    <AgentBranch
      key={child.id}
      node={child}
      currentAgent={currentAgent}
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
        <div className={indentClass ?? CLASS.stack} data-group-depth={depth}>
          {renderedChildren}
        </div>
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
        <div className={indentClass ?? CLASS.stack} data-group-depth={depth}>
          {renderedChildren}
        </div>
      </Disclosure>
    );
  }
  return (
    <Fragment>
      <AgentRow
        sub={node.sub}
        anchorId={node.id}
        current={node.sub.childRef === currentAgent}
        currentInside={!expanded && currentAgent ? findCurrent(visibleChildren, currentAgent, mode) : undefined}
        treeDepth={depth}
        treeParent={parent ? delegateRowName(parent) : undefined}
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
  // All owners in the same family see the same tree. A direct row
  // selection keeps the viewport we just clicked, even when the new owner
  // has never visited Agents. Other tabs keep their own saved positions.
  const inspector = activitySidebarStore.getState();
  const anchor = inspector.ref && inspector.views.get(inspector.ref)?.categories.agents?.anchor;
  if (inspector.open && inspector.tab === "agents" && anchor) {
    inspector.setCategoryView(sub.childRef, "agents", { anchor });
  }
  if (isMobileViewport()) {
    activitySidebarStore.getState().close();
    openTranscript(sub.childRef, sub.ownerRef);
  } else {
    enterAgentCascade(chain, undefined, scopeRef);
    activitySidebarStore.getState().selectOwner(sub.childRef);
  }
}

function drillInto(scopeRef: string): (sub: SessionDelegate, chain?: readonly SessionDelegate[]) => void {
  return (sub, chain) => drill(sub, chain, scopeRef);
}

// Preserve native buttons and the separate, independently operable fold
// controls. Navigation follows rendered rows, so a folded branch is skipped.
function navigateTree(event: KeyboardEvent<HTMLFieldSetElement>) {
  if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey || event.defaultPrevented) return;
  const source = event.target as HTMLElement;
  if (event.key === "ArrowRight" && source.matches("summary")) {
    const branch = source.closest("details");
    if (!branch) return;
    event.preventDefault();
    // A child can itself be a group heading with no selectable agent row.
    if (!branch.open) source.click();
    else branch.querySelector<HTMLElement>(":scope details > summary, button")?.focus();
    return;
  }
  const row = source.closest<HTMLElement>("[data-agent-depth]");
  if (!row) return;
  const rows = Array.from(event.currentTarget.querySelectorAll<HTMLElement>("[data-agent-depth]"));
  const index = rows.indexOf(row);
  const depth = Number(row.dataset.agentDepth);
  const fold = row.querySelector<HTMLButtonElement>("button[aria-expanded]");
  let next: HTMLElement | undefined;
  switch (event.key) {
    case "Home":
      next = rows[0];
      break;
    case "End":
      next = rows.at(-1);
      break;
    case "ArrowUp":
      next = rows[index - 1];
      break;
    case "ArrowDown":
      next = rows[index + 1];
      break;
    case "ArrowRight":
      if (fold?.ariaExpanded === "false") fold.click();
      else if (Number(rows[index + 1]?.dataset.agentDepth) > depth) next = rows[index + 1];
      break;
    case "ArrowLeft":
      if (fold?.ariaExpanded === "true") fold.click();
      else if (depth > 0) {
        // A parent represented by a disclosure has no row in this tree.
        const group = row.closest(`[data-group-depth="${depth - 1}"]`);
        if (group) {
          group.closest("details")?.querySelector("summary")?.focus();
          break;
        }
        next = rows
          .slice(0, index)
          .reverse()
          .find((item) => Number(item.dataset.agentDepth) === depth - 1);
      }
      break;
    default:
      return;
  }
  event.preventDefault();
  const target = next?.matches("button") ? next : next?.querySelector("button");
  target?.focus();
}

export function AgentsTab({ scope, now, onDrill, currentAgent }: ActivityTabBodyProps) {
  const handleDrill = onDrill ?? drillInto(scope.leaf.ref);
  const foldID = `${scope.leaf.ref}\0inactive-delegates`;
  const showRecent = scope.counts.activeSubagents === 0 && (scope.counts.delegatesTotal ?? 0) <= 5;
  const historyOpen = useDisclosureSnapshot((state) => isDisclosureOpenIn(state, foldID, showRecent));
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
  const { nodeByRow, activeRoots, settledRoots, activeCount, anchored } = useMemo(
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
  const tree = useRef<HTMLFieldSetElement>(null);
  // The selected agent can move between two independently folded trees
  // without changing identity. Re-open its path on that transition or when
  // a paged ancestor arrives, but respect manual folds on ordinary updates.
  const target = currentAgent ? rows.find((row) => row.childRef === currentAgent) : undefined;
  const path = target && nodeByRow.get(target)?.chain;
  const prefix = target?.terminal ? foldID : activeBranchPrefix;
  const selection = path && JSON.stringify([prefix, target?.terminal && showRecent, path.map((row) => row.childRef)]);
  const revealed = useRef<string | undefined>(undefined);
  useLayoutEffect(() => {
    if (!selection || !path) {
      revealed.current = undefined;
      return;
    }
    if (!tree.current || revealed.current === selection) return;
    revealed.current = selection;
    if (target?.terminal && !showRecent) setDisclosureOpen(foldID, true);
    for (const row of path.slice(0, -1)) {
      const node = nodeByRow.get(row);
      if (node) setDisclosureOpen(branchFoldID(prefix, node), true);
    }
  }, [selection, target, path, nodeByRow, prefix, foldID, showRecent]);
  const positioned = useRef(false);
  useLayoutEffect(() => {
    if (!selection) {
      positioned.current = false;
      return;
    }
    // Restore the saved viewport first. Only move if the current row is
    // outside it. Live activity updates must never pull a reader back.
    const frame = requestAnimationFrame(() => {
      const row = tree.current?.querySelector<HTMLElement>("button[aria-current]");
      if (!row) return;
      const panel = row.closest<HTMLElement>('[role="tabpanel"]');
      if (!panel) return;
      const viewport = panel.getBoundingClientRect();
      const box = row.getBoundingClientRect();
      // Leave one neighboring row in view on either side where possible.
      // Move only the tree and only as far as needed, never the workspace.
      const margin = Math.max(0, Math.min(box.height, (viewport.height - box.height) / 2));
      let delta = 0;
      if (box.top < viewport.top) delta = box.top - viewport.top - margin;
      else if (box.bottom > viewport.bottom) delta = box.bottom - viewport.bottom + margin;
      if (positioned.current && delta === 0) return;
      positioned.current = true;
      // A half-row at the top reads as a stray progress message beneath
      // the count. Reveal its name too if the selection still fits. Never
      // snap an ongoing scroll or move for an already visible sibling.
      const limit = panel.scrollHeight - panel.clientHeight;
      delta = Math.max(-panel.scrollTop, Math.min(delta, limit - panel.scrollTop));
      for (const item of panel.querySelectorAll<HTMLElement>("[data-agent-depth]")) {
        const candidate = item.getBoundingClientRect();
        if (candidate.bottom <= viewport.top + delta) continue;
        const aligned = Math.floor(candidate.top - viewport.top);
        if (aligned < delta) {
          const after = Math.ceil(candidate.bottom - viewport.top);
          if (box.bottom - aligned <= viewport.bottom) delta = aligned;
          else if (box.top - after >= viewport.top) delta = after;
        }
        break;
      }
      if (delta !== 0) panel.scrollTop += delta;
    });
    return () => cancelAnimationFrame(frame);
  }, [selection]);
  // Preserve a visible selection when the viewport shrinks, without
  // following activity or undoing a deliberate scroll away from the row.
  useLayoutEffect(() => {
    const panel = tree.current?.closest<HTMLElement>('[role="tabpanel"]');
    if (!panel || !selection || typeof ResizeObserver === "undefined") return;
    let height = panel.clientHeight;
    const observer = new ResizeObserver(() => {
      const previous = height;
      height = panel.clientHeight;
      if (!height || height >= previous) return;
      const row = tree.current?.querySelector<HTMLElement>("button[aria-current]");
      if (!row) return;
      const bottom = row.getBoundingClientRect().bottom - panel.getBoundingClientRect().top;
      if (bottom > height && bottom <= previous) panel.scrollTop += bottom - height;
    });
    observer.observe(panel);
    return () => observer.disconnect();
  }, [selection]);
  const history = (
    <div className={CLASS.stack}>
      {settledRoots.map((node) => (
        <AgentBranch
          key={node.id}
          node={node}
          currentAgent={currentAgent}
          foldPrefix={foldID}
          defaultExpanded={showRecent}
          revealedInactive={revealedInactive}
          revealedBranches={revealedBranches}
          mode="inactive"
          depth={0}
          now={now}
          onDrill={handleDrill}
        />
      ))}
    </div>
  );
  return (
    <ActivityCollectionGate noun="subagents" collection={collection} summary={summary} loadMore={loadMore}>
      <fieldset
        aria-label="Agent tree"
        data-agent-tree=""
        className={`${CLASS.stack} ${treeStyles.tree}`}
        ref={tree}
        onKeyDown={navigateTree}
      >
        {activeRoots.map((node) => (
          <AgentBranch
            key={node.id}
            node={node}
            currentAgent={currentAgent}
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
        {showRecent && settledRoots.length > 0 ? (
          history
        ) : settledRoots.length > 0 || historyOnly ? (
          <Disclosure
            id={foldID}
            defaultOpen={showRecent}
            summary={
              <span>
                {inactiveTotal === null
                  ? "Inactive subagents"
                  : `${inactiveTotal} inactive ${inactiveTotal === 1 ? "subagent" : "subagents"}`}
              </span>
            }
          >
            {history}
          </Disclosure>
        ) : null}
      </fieldset>
    </ActivityCollectionGate>
  );
}

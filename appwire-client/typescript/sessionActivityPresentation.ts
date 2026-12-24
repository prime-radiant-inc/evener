import {
  type ActivityDelegate,
  type ActivityEntry,
  type ActivitySessionNode,
  type ActivityTree,
  isFailedDelegateOutcome,
  isFailedJobOutcome,
} from "./activityData";
import type { SessionActivitySnapshot } from "./sessionActivityStore";
import type {
  SessionActivityContext,
  SessionActivityIssue,
  SessionActivitySummary,
  SessionDelegate,
  SessionWatch,
} from "./types.gen";

export interface SessionActivityPresentation {
  tree: ActivityTree | null;
  context: SessionActivityContext | null;
  summary: SessionActivitySummary | null;
  watches: readonly SessionWatch[];
  complete: boolean;
  pending: boolean;
  issues: readonly SessionActivityIssue[];
}

export interface DelegateLineage {
  parentOf: ReadonlyMap<SessionDelegate, SessionDelegate | undefined>;
  cyclic: ReadonlySet<SessionDelegate>;
  byChildRef: ReadonlyMap<string, readonly SessionDelegate[]>;
}

/** Resolves parent delegate links and cycle membership over loaded delegate rows,
 * stopping parent matching at declared root refs so root-owned delegates never
 * attach to a delegate row. */
export function resolveDelegateParents(rows: readonly SessionDelegate[], rootRefs?: Iterable<string>): DelegateLineage {
  const rootRefSet = rootRefs ? new Set(rootRefs) : undefined;
  const byChildRef = new Map<string, SessionDelegate[]>();
  for (const row of rows) {
    const candidates = byChildRef.get(row.childRef) ?? [];
    candidates.push(row);
    byChildRef.set(row.childRef, candidates);
  }
  const parentOf = new Map<SessionDelegate, SessionDelegate | undefined>();
  for (const row of rows) {
    if (rootRefSet?.has(row.ownerRef)) {
      parentOf.set(row, undefined);
      continue;
    }
    parentOf.set(
      row,
      byChildRef
        .get(row.ownerRef)
        ?.find(
          (candidate) =>
            candidate.rootRef === row.rootRef &&
            (!row.parentDelegateId || candidate.delegateId === row.parentDelegateId),
        ),
    );
  }
  const cyclic = new Set<SessionDelegate>();
  for (const row of rows) {
    const seen = new Set<SessionDelegate>([row]);
    let ancestor = parentOf.get(row);
    while (ancestor) {
      if (seen.has(ancestor)) {
        cyclic.add(row);
        break;
      }
      seen.add(ancestor);
      ancestor = parentOf.get(ancestor);
    }
  }
  return { parentOf, cyclic, byChildRef };
}

/** Projects already loaded evidence. Logical session IDs remain absent when
 * only an opaque routing ref is supplied; summary counts stay independent of
 * this tree's loaded-row counts. It owns no reads or response ordering. */
export function projectSessionActivity(snapshot: SessionActivitySnapshot): SessionActivityPresentation {
  const { context, summary, delegates, jobs, watches } = snapshot;
  const issues = [...delegates.issues, ...jobs.issues, ...watches.issues];
  const result: SessionActivityPresentation = {
    tree: null,
    context,
    summary,
    watches: watches.rows,
    complete: delegates.complete && jobs.complete && delegates.issues.length === 0 && jobs.issues.length === 0,
    pending: snapshot.summaryState.pending || delegates.pending || jobs.pending || watches.pending,
    issues,
  };
  if (!context) return result;
  const nodes = new Map<string, ActivitySessionNode>();
  const session = (ref: string): ActivitySessionNode => {
    let node = nodes.get(ref);
    if (!node) {
      node = {
        kind: "session",
        ref,
        label: ref,
        aggregate: "unknown",
        counts: { active: 0, failed: 0, completed: 0, complete: false },
        entries: [],
        branch: {},
      };
      nodes.set(ref, node);
    }
    return node;
  };
  const root = session(context.ref);
  root.sessionId = context.sessionId;
  const projected = new Map<SessionDelegate, ActivityDelegate>();
  for (const row of delegates.rows) projected.set(row, { ...row, branch: {} });
  let lineage: DelegateLineage | undefined;
  const delegateParents = () => {
    lineage ??= resolveDelegateParents(delegates.rows, [context.ref]);
    return lineage;
  };
  let orphaned = false;
  for (const row of delegates.rows) {
    const delegate = projected.get(row);
    if (!delegate) continue;
    const entry: ActivityEntry = { kind: "delegate", delegate };
    if (row.ownerRef === context.ref) {
      root.entries.push(entry);
      continue;
    }
    const { parentOf, cyclic } = delegateParents();
    if (parentOf.get(row) && !cyclic.has(row)) session(row.ownerRef).entries.push(entry);
    else {
      root.entries.push(entry);
      orphaned = true;
    }
  }
  for (const row of jobs.rows) {
    let owner = root;
    if (row.ownerRef !== context.ref) {
      const { byChildRef, cyclic } = delegateParents();
      if (byChildRef.get(row.ownerRef)?.some((candidate) => !cyclic.has(candidate))) owner = session(row.ownerRef);
      else orphaned = true;
    }
    if (owner.ref === row.ownerRef && !owner.sessionId) owner.sessionId = row.ownerSessionId;
    owner.entries.push({ kind: "shell", job: { ...row } });
  }
  for (const row of delegates.rows) {
    const delegate = projected.get(row);
    if (!delegate) continue;
    const ownerSessionId = nodes.get(row.ownerRef)?.sessionId;
    if (ownerSessionId) delegate.ownerSessionId = ownerSessionId;
    if (row.rootRef === context.ref) delegate.rootSessionId = context.sessionId;
    if (!lineage) continue;
    const child = nodes.get(row.childRef);
    if (child && child !== root && child.entries.length > 0 && !lineage.cyclic.has(row)) {
      delegate.child = child;
      if (child.sessionId) delegate.childSessionId = child.sessionId;
    }
  }
  result.complete &&= !orphaned && context.ancestryKnown;
  const finish = (node: ActivitySessionNode): void => {
    for (const entry of node.entries) {
      const row = entry.kind === "shell" ? entry.job : entry.delegate;
      if (row.terminal !== true) node.counts.active += 1;
      else if (entry.kind === "shell" ? isFailedJobOutcome(row.outcome) : isFailedDelegateOutcome(row.outcome))
        node.counts.failed += 1;
      else node.counts.completed += 1;
      if (entry.kind === "delegate" && entry.delegate.child) {
        finish(entry.delegate.child);
        node.counts.active += entry.delegate.child.counts.active;
        node.counts.failed += entry.delegate.child.counts.failed;
        node.counts.completed += entry.delegate.child.counts.completed;
      }
    }
    node.counts.complete = result.complete;
    node.branch = result.complete ? {} : { truncated: true };
    node.aggregate =
      node.counts.active > 0
        ? "working"
        : node.counts.failed > 0
          ? "failed"
          : node.counts.completed > 0
            ? "completed"
            : "unknown";
  };
  finish(root);
  // Rendering revision is deliberately not an epoch or ordering authority.
  result.tree = { revision: 0, root };
  return result;
}

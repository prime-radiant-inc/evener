// Activity context and summary are authoritative for the selected session.
// Navigation supplies title, Tasks, branch and update time for that exact row.
import type { NavigationSessionSummary, SessionActivitySnapshot, SessionActivitySummary } from "@evener/appwire-client";
import { taskSettledCount } from "@evener/appwire-client";
import { type NavigationStoreState, selectSessionSummary } from "../../stores/navigation/selectors";

export type ActivityTab = "about" | "links" | "agents" | "jobs" | "watches" | "tasks";
export interface ScopeCrumb {
  ref: string;
  title: string;
}
export interface ScopeCounts {
  linksTotal: number | null;
  activeSubagents: number | null;
  delegatesTotal: number | null;
  runningJobs: number | null;
  jobsTotal: number | null;
  armedWatches: number | null;
  watchesTotal: number | null;
  tasksSettled: number;
  tasksTotal: number;
}
export interface ActivityScope {
  leaf: Pick<
    NavigationSessionSummary,
    "ref" | "title" | "tasks" | "ask_pending" | "approval_pending" | "awaiting_answer"
  > &
    Partial<Pick<NavigationSessionSummary, "branch" | "updated_at">>;
  path: ScopeCrumb[];
  ancestryKnown: boolean;
  counts: ScopeCounts;
  activity: SessionActivitySnapshot | null;
}

/** Subagents are counted at every depth (useSubagentCounts), the other
 * kinds for the session itself. */
export function scopeCounts(
  session: Pick<ActivityScope["leaf"], "tasks">,
  activity: SessionActivitySnapshot | null,
  subagents: SessionActivitySummary["delegates"] | null,
  linksTotal: number | null = null,
): ScopeCounts {
  const summary = activity?.summary;
  return {
    linksTotal,
    activeSubagents: subagents?.active ?? null,
    delegatesTotal: subagents?.total ?? null,
    runningJobs: summary?.jobs.known ? summary.jobs.active : null,
    jobsTotal: summary?.jobs.known ? summary.jobs.total : null,
    armedWatches: summary?.watches.known ? summary.watches.active : null,
    watchesTotal: summary?.watches.known ? summary.watches.total : null,
    // The panel's settled group and the inline card's meter count the same
    // tasks, so the chip must too.
    tasksSettled: session.tasks ? taskSettledCount(session.tasks) : 0,
    tasksTotal: session.tasks?.total ?? 0,
  };
}

export function deriveScope(
  navigation: NavigationStoreState,
  ref: string,
  activity: SessionActivitySnapshot | null,
  // Required, so no surface that shows the Agents count can leave it out.
  subagents: SessionActivitySummary["delegates"] | null,
  linksTotal: number | null = null,
  taskProgress?: NavigationSessionSummary["tasks"],
): ActivityScope {
  const row = selectSessionSummary(ref, navigation);
  const rowMatches = row?.ref === ref;
  const tasks = taskProgress ?? (rowMatches ? row.tasks : undefined);
  const runtime = activity?.runtime;
  const askPending = runtime?.askPending ?? (rowMatches ? row.ask_pending === true : false);
  const approvalPending = runtime?.approvalPending ?? (rowMatches ? row.approval_pending === true : false);
  const awaitingAnswer = runtime?.awaitingAnswer ?? (rowMatches ? row.awaiting_answer === true : false);
  const leaf = {
    ref,
    title: rowMatches ? row.title : ref,
    ...(rowMatches ? { branch: row.branch, updated_at: row.updated_at } : {}),
    ...(tasks ? { tasks } : {}),
    ...(askPending ? { ask_pending: true } : {}),
    ...(approvalPending ? { approval_pending: true } : {}),
    ...(awaitingAnswer ? { awaiting_answer: true } : {}),
  };
  const context = activity?.context;
  const ancestryKnown = context?.ancestryKnown === true;
  return {
    leaf,
    path: [
      ...(ancestryKnown
        ? context.ancestors.map((ancestor) => ({ ref: ancestor.ref, title: ancestor.title || ancestor.ref }))
        : []),
      { ref, title: leaf.title },
    ],
    ancestryKnown,
    counts: scopeCounts(leaf, activity, subagents, linksTotal),
    activity,
  };
}

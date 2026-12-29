import { useMemo } from "react";
import { useShallow } from "zustand/react/shallow";
import { selectSessionSummary } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { useSessionActivitySelector, useSubagentCounts } from "../../stores/sessionActivity";
import { useTasksPanelStore } from "../../stores/tasksPanel";
import { useThreadsStore } from "../../stores/threads";
import { scopeCounts } from "./statusScope";

// Nested agents may have no navigation row. Reuse their live task aggregate
// and the existing list when available, without starting an extra read.
export function useActivityTasks(sessionRef: string | null) {
  const navigation = useNavigationStore(
    useShallow((state) => {
      const progress = sessionRef ? selectSessionSummary(sessionRef, state)?.tasks : undefined;
      return progress && { total: progress.total, done: progress.done, cancelled: progress.cancelled };
    }),
  );
  const thread = useThreadsStore(
    useShallow((state) => {
      const tasks = sessionRef ? state.threads.get(sessionRef)?.tasks : null;
      return tasks ? { total: tasks.total, done: tasks.done, cancelled: tasks.cancelled } : undefined;
    }),
  );
  const rows = useTasksPanelStore((state) => (sessionRef ? state.entries.get(sessionRef)?.rows : undefined));
  return useMemo(() => {
    if (thread || navigation) return thread ?? navigation;
    if (!rows) return undefined;
    const done = rows.filter((task) => task.status === "done").length;
    const cancelled = rows.filter((task) => task.status === "cancelled").length;
    return { total: rows.length, done, cancelled };
  }, [thread, navigation, rows]);
}

export function useActivityScope(sessionRef: string, agentTreeRef = sessionRef) {
  const tasks = useActivityTasks(sessionRef);
  const subagents = useSubagentCounts(agentTreeRef);
  const { snapshot: counts } = useSessionActivitySelector(
    sessionRef,
    "session",
    useShallow((activity) => scopeCounts({ tasks }, activity, subagents)),
  );
  return { counts };
}

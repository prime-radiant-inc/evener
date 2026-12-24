import { useShallow } from "zustand/react/shallow";
import { selectSessionSummary } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { useSessionActivitySelector, useSubagentCounts } from "../../stores/sessionActivity";
import { scopeCounts } from "./statusScope";

export function useActivityScope(sessionRef: string) {
  const tasks = useNavigationStore(
    useShallow((state) => {
      const progress = selectSessionSummary(sessionRef, state)?.tasks;
      return progress && { total: progress.total, done: progress.done, cancelled: progress.cancelled };
    }),
  );
  const subagents = useSubagentCounts(sessionRef);
  const { snapshot: counts } = useSessionActivitySelector(
    sessionRef,
    "session",
    useShallow((activity) => scopeCounts({ tasks }, activity, subagents)),
  );
  return { counts };
}

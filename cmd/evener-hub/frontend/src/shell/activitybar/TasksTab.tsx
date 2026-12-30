// The Tasks tab: the task list itself, unfolded in the sidebar - the same
// TasksPanelBody the tasks pane renders, fed by the shared thread-model
// subscription (stores/useThreadModel.ts). Counts live in the tab label;
// the body starts with the task groups.

import { useEffect } from "react";
import { TasksPanelBody, taskDisclosureId, taskSettledGroupId } from "../../panes/session/chrome/TasksPanel";
import { tasksPanelStore, useTasksPanelStore } from "../../stores/tasksPanel";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton } from "../../widgets";
import { setDisclosureOpen } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { useActivityScrollProgress, useActivityScrollToAnchor } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import { activityPlaceholderLines } from "./activityPlaceholders";
import { activitySidebarStore, useActivitySidebarStore } from "./activitySidebarStore";
import type { ActivityTabBodyProps } from "./activityTabs";
import layout from "./workLists.module.css";

const CLASS = {
  stack: requireClass(styles.stack, "activitybar.module.css", "stack"),
  taskList: requireClass(styles.taskList, "activitybar.module.css", "taskList"),
};

export function TasksTab({ scope }: ActivityTabBodyProps) {
  const ref = scope.leaf.ref;
  const model = useThreadModel(ref);
  const entry = useTasksPanelStore((state) => state.entries.get(ref));
  const taskReveal = useActivitySidebarStore((state) => state.taskReveal);
  const scrollToAnchor = useActivityScrollToAnchor();
  useActivityScrollProgress(
    entry?.rows?.map((task) => taskDisclosureId(ref, task.id)) ?? [],
    !!entry && entry.rows !== null && !entry.loading && !entry.failure && !entry.daemonGone && !entry.unsupported,
  );
  useEffect(() => {
    if (!taskReveal || taskReveal.ref !== ref || !model) return;
    // Read live store state rather than the render closure so a mount-time
    // refresh started by child TasksPanelBody marks loading before we decide
    // a cached list lacks the requested task.
    const liveEntry = tasksPanelStore.getState().entries.get(ref) ?? entry;
    const task = liveEntry?.rows?.find((row) => row.id === taskReveal.taskId);
    if (task) {
      activitySidebarStore.getState().clearTaskReveal(taskReveal.seq);
      const disclosureId = taskDisclosureId(ref, task.id);
      setDisclosureOpen(disclosureId, true);
      if (task.status === "done" || task.status === "cancelled") {
        setDisclosureOpen(taskSettledGroupId(ref), true);
      }
      scrollToAnchor({ id: disclosureId, offset: 0 });
      return;
    }
    if (!liveEntry || liveEntry.loading) return;
    if (liveEntry.rows !== null || liveEntry.failure || liveEntry.daemonGone || liveEntry.unsupported) {
      activitySidebarStore.getState().clearTaskReveal(taskReveal.seq);
    }
  }, [entry, model, ref, scrollToAnchor, taskReveal]);
  if (!model) {
    return <Skeleton lines={activityPlaceholderLines(scope.counts.tasksTotal)} />;
  }
  return (
    <div className={`${CLASS.stack} ${CLASS.taskList} ${layout.tasks}`}>
      <TasksPanelBody sessionRef={ref} model={model} showSummary={false} />
    </div>
  );
}

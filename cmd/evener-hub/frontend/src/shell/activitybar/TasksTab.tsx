// The Tasks tab: the task list itself, unfolded in the sidebar - the same
// TasksPanelBody the tasks pane renders, fed by the shared thread-model
// subscription (stores/useThreadModel.ts). Counts live in the tab label;
// the body starts with the task groups.

import { useEffect } from "react";
import { TasksPanelBody, taskDisclosureId, taskSettledGroupId } from "../../panes/session/chrome/TasksPanel";
import { useTasksPanelStore } from "../../stores/tasksPanel";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton } from "../../widgets";
import { setDisclosureOpen } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { useActivityScrollProgress, useActivityScrollToAnchor } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import { activityPlaceholderLines } from "./activityPlaceholders";
import { activitySidebarStore, useActivitySidebarStore } from "./activitySidebarStore";
import type { ActivityTabBodyProps } from "./activityTabs";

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
  const settled = Boolean(entry && (entry.rows !== null || entry.failure || entry.daemonGone || entry.unsupported));
  useActivityScrollProgress(
    entry?.rows?.map((task) => taskDisclosureId(ref, task.id)) ?? [],
    !!entry && entry.rows !== null && !entry.loading && !entry.failure && !entry.daemonGone && !entry.unsupported,
  );
  useEffect(() => {
    if (!taskReveal || taskReveal.ref !== ref || !settled) return;
    activitySidebarStore.getState().clearTaskReveal(taskReveal.seq);
    const task = entry?.rows?.find((row) => row.id === taskReveal.taskId);
    if (!task) return;
    const disclosureId = taskDisclosureId(ref, task.id);
    setDisclosureOpen(disclosureId, true);
    if (task.status === "done" || task.status === "cancelled") {
      setDisclosureOpen(taskSettledGroupId(ref), true);
    }
    scrollToAnchor({ id: disclosureId, offset: 0 });
  }, [entry, ref, scrollToAnchor, settled, taskReveal]);
  if (!model) {
    return <Skeleton lines={activityPlaceholderLines(scope.counts.tasksTotal)} />;
  }
  return (
    <div className={`${CLASS.stack} ${CLASS.taskList}`}>
      <TasksPanelBody sessionRef={ref} model={model} showSummary={false} />
    </div>
  );
}

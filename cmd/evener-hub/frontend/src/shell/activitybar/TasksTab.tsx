// The Tasks tab: the task list itself, unfolded in the sidebar - the same
// TasksPanelBody the tasks pane renders, fed by the shared thread-model
// subscription (stores/useThreadModel.ts). Counts live in the tab label;
// the body starts with the task groups.

import { useLayoutEffect } from "react";
import { TasksPanelBody, taskDisclosureId } from "../../panes/session/chrome/TasksPanel";
import { useTasksPanelStore } from "../../stores/tasksPanel";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton, setDisclosureOpen } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { useActivityScrollProgress } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import { activityPlaceholderLines } from "./activityPlaceholders";
import { useActivitySidebarStore } from "./activitySidebarStore";
import type { ActivityTabBodyProps } from "./activityTabs";

const CLASS = {
  stack: requireClass(styles.stack, "activitybar.module.css", "stack"),
  taskList: requireClass(styles.taskList, "activitybar.module.css", "taskList"),
};

export function TasksTab({ scope }: ActivityTabBodyProps) {
  const ref = scope.leaf.ref;
  const model = useThreadModel(ref);
  const entry = useTasksPanelStore((state) => state.entries.get(ref));
  const anchor = useActivitySidebarStore((state) => state.views.get(ref)?.categories.tasks?.anchor);
  useLayoutEffect(() => {
    if (!anchor || !entry?.rows) return;
    const settled = entry.rows.some(
      (task) => taskDisclosureId(ref, task.id) === anchor.id && (task.status === "done" || task.status === "cancelled"),
    );
    if (settled) setDisclosureOpen(`${ref}\0settled-group`, true);
  }, [anchor, entry?.rows, ref]);
  useActivityScrollProgress(
    entry?.rows?.map((task) => taskDisclosureId(ref, task.id)) ?? [],
    !!entry && entry.rows !== null && !entry.loading && !entry.failure && !entry.daemonGone && !entry.unsupported,
  );
  if (!model) {
    return <Skeleton lines={activityPlaceholderLines(scope.counts.tasksTotal)} />;
  }
  return (
    <div className={`${CLASS.stack} ${CLASS.taskList}`}>
      <TasksPanelBody sessionRef={ref} model={model} showSummary={false} />
    </div>
  );
}

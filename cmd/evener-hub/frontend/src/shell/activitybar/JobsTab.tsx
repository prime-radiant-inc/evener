// Current jobs stay visible; terminal history
// unfolds without changing the shared collection's visible-page demand.

import { activityNodeID, type JobActivityJob } from "@evener/appwire-client";
import { useSessionActivity } from "../../stores/sessionActivity";
import { Disclosure } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { ActivityCollectionGate } from "./ActivityCollectionGate";
import { useActivityScrollProgress } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import { JobRow } from "./activityRows";
import type { ActivityTabBodyProps } from "./activityTabs";
import { openActivityJob } from "./openActivityJob";
import layout from "./workLists.module.css";

const CLASS = {
  stack: requireClass(styles.stack, "activitybar.module.css", "stack"),
};

export function JobsTab({ scope, now }: ActivityTabBodyProps) {
  const { snapshot, loadMore } = useSessionActivity(scope.leaf.ref, "session", "jobs");
  const collection = snapshot?.jobs;
  const summary = snapshot?.summary?.jobs;
  const completedTotal = summary?.known ? summary.total - summary.active : null;
  useActivityScrollProgress(
    collection?.rows.map((job) => activityNodeID({ ...job, kind: "shell" })) ?? [],
    collection?.complete ?? false,
    collection?.hasMore ?? false,
  );
  const rows = collection?.rows ?? [];
  const running = rows.filter((job) => !job.terminal);
  const completed = rows.filter((job) => job.terminal);
  // Only flatten a short history once the whole list is known. An early
  // terminal-only page can otherwise hide that a later job is still running.
  const shortHistory =
    collection?.complete &&
    !collection.hasMore &&
    running.length === 0 &&
    completed.length <= 5 &&
    (!summary?.known || (summary.active === 0 && summary.total === completed.length));
  const renderJob = (job: JobActivityJob) => {
    const { transcriptRef } = job;
    return (
      <JobRow
        key={activityNodeID({ ...job, kind: "shell" })}
        job={job}
        now={now}
        onOpen={transcriptRef ? () => openActivityJob(transcriptRef, job.ownerRef) : undefined}
      />
    );
  };
  return (
    <div className={layout.jobs}>
      <ActivityCollectionGate noun="jobs" collection={collection} summary={summary} loadMore={loadMore}>
        {running.map(renderJob)}
        {shortHistory ? (
          completed.map(renderJob)
        ) : completed.length > 0 ? (
          <Disclosure
            id={`${scope.leaf.ref}\0completed-jobs`}
            summary={
              <span>
                {completedTotal === null
                  ? "Completed jobs"
                  : `${completedTotal} completed ${completedTotal === 1 ? "job" : "jobs"}`}
              </span>
            }
          >
            <div className={CLASS.stack}>{completed.map(renderJob)}</div>
          </Disclosure>
        ) : null}
      </ActivityCollectionGate>
    </div>
  );
}

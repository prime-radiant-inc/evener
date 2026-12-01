import { DetailsPanelBody } from "../../panes/session/chrome/DetailsPanel";
import { useNowTick, WORK_TICK_MS } from "../../panes/session/liveness";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton } from "../../widgets";
import { useClient } from "../clientContext";
import { useLocalSessionGit } from "../gitLocation";
import { watchCountLabel } from "../rail/railNodes";
import type { ActivityScope } from "../statusbar/statusScope";

export function AboutTab({ scope }: { scope: ActivityScope }) {
  const model = useThreadModel(scope.leaf.ref);
  const now = useNowTick(WORK_TICK_MS);
  const branch = model?.gitBranch || scope.leaf.branch;
  const resolvedGit = useLocalSessionGit(useClient(), scope.leaf.ref, model, branch);
  if (!model) return <Skeleton lines={2} />;
  const { activeSubagents, delegatesTotal, runningJobs, armedWatches, watchesTotal } = scope.counts;
  return (
    <DetailsPanelBody
      model={model}
      now={now}
      branch={branch}
      updatedAt={scope.leaf.updated_at || undefined}
      resolvedGit={resolvedGit}
      progress={{
        agents:
          activeSubagents !== null && delegatesTotal !== null
            ? { running: activeSubagents, done: delegatesTotal - activeSubagents }
            : undefined,
        tasks: scope.leaf.tasks,
        jobs: runningJobs,
        watches: watchesTotal && armedWatches !== null ? watchCountLabel(armedWatches, watchesTotal) : undefined,
      }}
    />
  );
}

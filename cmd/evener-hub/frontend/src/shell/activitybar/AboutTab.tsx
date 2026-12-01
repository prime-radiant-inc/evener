import { DetailsPanelBody } from "../../panes/session/chrome/DetailsPanel";
import { useNowTick, WORK_TICK_MS } from "../../panes/session/liveness";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton } from "../../widgets";
import { useClient } from "../clientContext";
import { useLocalSessionGit } from "../gitLocation";
import type { ActivityScope } from "../statusbar/statusScope";

export function AboutTab({ scope }: { scope: ActivityScope }) {
  const model = useThreadModel(scope.leaf.ref);
  const now = useNowTick(WORK_TICK_MS);
  const resolvedGit = useLocalSessionGit(useClient(), scope.leaf.ref, model);
  if (!model) return <Skeleton lines={2} />;
  return <DetailsPanelBody model={model} now={now} resolvedGit={resolvedGit} />;
}

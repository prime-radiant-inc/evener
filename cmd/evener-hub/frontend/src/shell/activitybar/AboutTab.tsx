import { DetailsPanelBody } from "../../panes/session/chrome/DetailsPanel";
import { NotesPanelBody } from "../../panes/session/chrome/NotesPanel";
import { useNowTick, WORK_TICK_MS } from "../../panes/session/liveness";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton } from "../../widgets";
import { useClient } from "../clientContext";
import { useLocalSessionGit } from "../gitLocation";
import type { ActivityScope } from "../statusbar/statusScope";
import styles from "./aboutdetails.module.css";

export function AboutTab({ scope }: { scope: ActivityScope }) {
  const model = useThreadModel(scope.leaf.ref);
  const now = useNowTick(WORK_TICK_MS);
  const branch = model?.gitBranch || scope.leaf.branch;
  const resolvedGit = useLocalSessionGit(useClient(), scope.leaf.ref, model, branch);
  if (!model) return <Skeleton lines={2} />;
  return (
    <div className={styles.about} data-about-view="">
      <div className={styles.notes} data-about-notes="">
        <NotesPanelBody key={scope.leaf.ref} sessionRef={scope.leaf.ref} model={model} compact />
      </div>
      <div className={styles.details} data-about-details="">
        <DetailsPanelBody
          showHeadings
          model={model}
          now={now}
          branch={branch}
          updatedAt={scope.leaf.updated_at || undefined}
          resolvedGit={resolvedGit}
        />
      </div>
    </div>
  );
}

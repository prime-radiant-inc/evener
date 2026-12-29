import { useEffect, useRef } from "react";
import { DetailsPanelBody } from "../../panes/session/chrome/DetailsPanel";
import { NotesPanelBody } from "../../panes/session/chrome/NotesPanel";
import { useNowTick, WORK_TICK_MS } from "../../panes/session/liveness";
import { useThreadModel } from "../../stores/useThreadModel";
import { Skeleton } from "../../widgets";
import { useClient } from "../clientContext";
import { useLocalSessionGit } from "../gitLocation";
import type { ActivityScope } from "../statusbar/statusScope";
import styles from "./aboutdetails.module.css";
import { activitySidebarStore, useActivitySidebarStore } from "./activitySidebarStore";

export function AboutTab({ scope }: { scope: ActivityScope }) {
  const model = useThreadModel(scope.leaf.ref);
  const now = useNowTick(WORK_TICK_MS);
  const branch = model?.gitBranch || scope.leaf.branch;
  const resolvedGit = useLocalSessionGit(useClient(), scope.leaf.ref, model, branch);
  const focus = useActivitySidebarStore((s) => s.noteFocus);
  const editor = useRef<HTMLTextAreaElement>(null);
  const notes = useRef<HTMLDivElement>(null);
  const ready = !!model;
  useEffect(() => {
    if (!ready || focus?.ref !== scope.leaf.ref) return;
    // Let the overview finish its initial tab focus before focusing a requested note.
    let frame = requestAnimationFrame(() => {
      frame = requestAnimationFrame(() => {
        if (activitySidebarStore.getState().noteFocus !== focus) return;
        notes.current?.scrollIntoView({ block: "nearest" });
        (editor.current ?? notes.current)?.focus({ preventScroll: true });
        activitySidebarStore.setState({ noteFocus: null });
      });
    });
    return () => cancelAnimationFrame(frame);
  }, [focus, scope.leaf.ref, ready]);
  if (!model) return <Skeleton lines={2} />;
  return (
    <div className={styles.about} data-about-view="">
      <div ref={notes} tabIndex={-1} className={styles.notes} data-about-notes="">
        <NotesPanelBody key={scope.leaf.ref} sessionRef={scope.leaf.ref} model={model} editorRef={editor} compact />
      </div>
      <div className={styles.details} data-about-details="">
        <DetailsPanelBody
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

import { type EntityLinkTarget, type EntityView, statedIntentOf } from "@evener/appwire-client";
import type { ReactNode } from "react";
import { WatchGlyph } from "../../../shell/rail/railIcons";
import { useNavigationStore } from "../../../stores/navigation/store";
import { useTasksPanelStore } from "../../../stores/tasksPanel";
import { useThreadsStore } from "../../../stores/threads";
import { useTranscriptRenderContext } from "../../../transcriptDisplay/renderContext";
import { ToolIcon } from "../../../widgets";
import { navigationSummaryFor } from "../threadTitle";
import styles from "./entityref.module.css";

const icons = { job: "job", agent: "delegate", session: "transcript", task: "tasks" } as const;

function suffix(target: EntityLinkTarget) {
  if (target.kind === "task") return target.id;
  if (target.kind === "session") return target.ref.slice(target.ref.indexOf(":") + 1).slice(-8);
  return target.kind === "job" ? target.id.slice(target.id.lastIndexOf("_") + 1) : target.id.slice(-8);
}

type RenderTitle = (title?: string) => ReactNode;

function TaskTitle({ scopeRef, id, children }: { scopeRef: string; id: number; children: RenderTitle }) {
  const current = useTranscriptRenderContext().thread?.tasks?.current;
  const title = useTasksPanelStore(
    (state) => state.entries.get(scopeRef)?.rows?.find((row) => row.id === id)?.description,
  );
  return children(title?.trim() || (current?.id === id ? current.description.trim() : undefined));
}

function SessionTitle({ sessionRef, children }: { sessionRef: string; children: RenderTitle }) {
  const { thread } = useTranscriptRenderContext();
  const live = useThreadsStore((state) => state.threads.get(sessionRef)?.name);
  const threadTitle = live?.trim() || (thread?.ref === sessionRef && thread.name?.trim());
  const title = useNavigationStore((state) => threadTitle || navigationSummaryFor(sessionRef, state)?.title?.trim());
  return children(title);
}

export function EntityLinkLabel({
  id,
  target,
  view,
  scopeRef,
  children,
}: {
  id: string;
  target: EntityLinkTarget;
  view?: EntityView;
  scopeRef: string;
  children?: ReactNode;
}) {
  const { kind } = target;
  const words = (name?: ReactNode) => (
    <span className={name ? undefined : styles.handle}>
      <span
        className={styles.linkGlyph}
        id={`${id}-kind`}
        role="img"
        aria-hidden="true"
        aria-label={name ? kind : undefined}
      >
        {kind === "watch" ? <WatchGlyph className={styles.watchGlyph} /> : <ToolIcon kind={icons[kind]} size={12} />}
      </span>
      <span id={id} className={styles.linkWords}>
        {name || (
          <>
            {kind} <code>{suffix(target)}</code>
          </>
        )}
      </span>
    </span>
  );
  if (children) return words(children);
  if (target.kind === "task")
    return (
      <TaskTitle scopeRef={scopeRef} id={target.id}>
        {words}
      </TaskTitle>
    );
  if (target.kind === "session") return <SessionTitle sessionRef={target.ref}>{words}</SessionTitle>;
  switch (view?.kind) {
    case "job":
      return words(statedIntentOf(view.row.job)?.trim());
    case "delegate":
      return words(view.name?.trim());
    case "watch":
      return words(view.watch.note?.trim());
    default:
      return words();
  }
}

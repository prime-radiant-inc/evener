import { type EntityLinkTarget, type EntityView, statedIntentOf } from "@evener/appwire-client";
import { WatchGlyph } from "../../../shell/rail/railIcons";
import { useNavigationStore } from "../../../stores/navigation/store";
import { useTasksPanelStore } from "../../../stores/tasksPanel";
import { useThreadsStore } from "../../../stores/threads";
import { useTranscriptRenderContext } from "../../../transcriptDisplay/renderContext";
import { ToolIcon } from "../../../widgets";
import { navigationSummaryFor } from "../threadTitle";
import styles from "./entityref.module.css";

const icons = { job: "job", agent: "delegate", session: "transcript", task: "tasks" } as const;

export function EntityLinkGlyph({ kind }: { kind: EntityLinkTarget["kind"] }) {
  return kind === "watch" ? (
    <WatchGlyph className={styles.linkGlyph} />
  ) : (
    <span className={styles.linkGlyph}>
      <ToolIcon kind={icons[kind]} size={12} />
    </span>
  );
}

function Handle({ kind, suffix }: { kind: EntityLinkTarget["kind"]; suffix: string | number }) {
  return (
    <>
      {kind} <code>{suffix}</code>
    </>
  );
}

function TaskLabel({ scopeRef, id }: { scopeRef: string; id: number }) {
  const current = useTranscriptRenderContext().thread?.tasks?.current;
  const title = useTasksPanelStore(
    (state) => state.entries.get(scopeRef)?.rows?.find((row) => row.id === id)?.description,
  );
  return title?.trim() || (current?.id === id && current.description.trim()) || <Handle kind="task" suffix={id} />;
}

function SessionLabel({ sessionRef }: { sessionRef: string }) {
  const { thread } = useTranscriptRenderContext();
  const live = useThreadsStore((state) => state.threads.get(sessionRef)?.name);
  const summary = useNavigationStore((state) => navigationSummaryFor(sessionRef, state)?.title);
  const id = sessionRef.slice(sessionRef.indexOf(":") + 1);
  return (
    live?.trim() ||
    (thread?.ref === sessionRef && thread.name?.trim()) ||
    summary?.trim() || <Handle kind="session" suffix={id.slice(-8)} />
  );
}

export function EntityLinkLabel({
  target,
  view,
  scopeRef,
}: {
  target: EntityLinkTarget;
  view?: EntityView;
  scopeRef: string;
}) {
  if (target.kind === "task") return <TaskLabel scopeRef={scopeRef} id={target.id} />;
  if (target.kind === "session") return <SessionLabel sessionRef={target.ref} />;
  const title =
    view?.kind === "job" ? statedIntentOf(view.row.job) : view?.kind === "delegate" ? view.name : view?.watch.note;
  const suffix = target.kind === "job" ? target.id.slice(target.id.lastIndexOf("_") + 1) : target.id.slice(-8);
  return title?.trim() || <Handle kind={target.kind} suffix={suffix} />;
}

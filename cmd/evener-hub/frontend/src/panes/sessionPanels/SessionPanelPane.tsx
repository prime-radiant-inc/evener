import type { ThreadModel } from "@evener/appwire-client";
import { useClient } from "../../shell/clientContext";
import { useLocalSessionGit } from "../../shell/gitLocation";
import type { PaneProps } from "../../shell/paneRegistry";
import { useNavigationStore } from "../../stores/navigation/store";
import { useThreadModel } from "../../stores/useThreadModel";
import { Loader, PaneScaffold } from "../../widgets";
import { DetailsPanelBody } from "../session/chrome/DetailsPanel";
import { TasksPanelBody } from "../session/chrome/TasksPanel";
import { useNowTick, WORK_TICK_MS } from "../session/liveness";
import { resolveThreadName } from "../session/threadTitle";
import { type SessionPanelKind, type SessionPanelParams, sessionPanelTitle } from "./index";

export interface SessionPanelPaneProps extends PaneProps<SessionPanelParams> {
  kind: SessionPanelKind;
}

function isSessionPanelParams(value: SessionPanelParams): value is SessionPanelParams {
  return typeof value?.ref === "string" && value.ref.length > 0;
}

function DetailsPaneBody({ sessionRef, model }: { sessionRef: string; model: ThreadModel }) {
  const now = useNowTick(WORK_TICK_MS);
  const resolvedGit = useLocalSessionGit(useClient(), sessionRef, model);
  return <DetailsPanelBody model={model} now={now} resolvedGit={resolvedGit} />;
}

export function SessionPanelPane({ params, paneId, focused, kind }: SessionPanelPaneProps) {
  if (!isSessionPanelParams(params)) {
    throw new Error("SessionPanelPane: params.ref must be a non-empty string");
  }
  const { ref } = params;
  const model = useThreadModel(ref);

  const name = useNavigationStore((state) => resolveThreadName(ref, model?.name, state));
  const title = sessionPanelTitle(kind, ref, name);

  if (!model) {
    return (
      <PaneScaffold title={title} paneId={paneId} focused={focused} scaffoldMarker={`session-panel:${kind}:${ref}`}>
        <Loader label="Loading session panel" />
      </PaneScaffold>
    );
  }

  const body =
    kind === "tasks" ? (
      <TasksPanelBody sessionRef={ref} model={model} />
    ) : (
      <DetailsPaneBody sessionRef={ref} model={model} />
    );

  return (
    <PaneScaffold title={title} paneId={paneId} focused={focused} scaffoldMarker={`session-panel:${kind}:${ref}`}>
      <div data-pane-id={paneId}>{body}</div>
    </PaneScaffold>
  );
}

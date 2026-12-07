import { requestPaneFocus, workspaceStore } from "../../shell/workspace";
// Importing the opener registers the "schedules" pane type (side effect of
// ./index) so the pane is guaranteed registered before workspaceStore routes
// it through the host without editing AppShell.tsx.
import "./index";

export function openSchedules(): string {
  const paneId = workspaceStore.getState().openPane("schedules", {});
  requestPaneFocus(paneId);
  return paneId;
}

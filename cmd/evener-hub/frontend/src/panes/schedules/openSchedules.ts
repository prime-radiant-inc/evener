import { requestPaneFocus, workspaceStore } from "../../shell/workspace";
// Importing the opener registers the "schedules" pane type (side effect of
// ./index) so the pane is guaranteed registered before workspaceStore opens it.
import "./index";

export function openSchedules(): string {
  // Open in the closeable secondary slot so Welcome stays in main on "/".
  const paneId = workspaceStore.getState().openPane("schedules", {}, { slot: "secondary" });
  requestPaneFocus(paneId);
  return paneId;
}

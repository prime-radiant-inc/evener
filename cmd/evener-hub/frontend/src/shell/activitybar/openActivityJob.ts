import { openTranscript } from "../../panes/session/transcript/openTranscript";
import { isMobileViewport } from "../useIsMobile";
import { workspaceStore } from "../workspace";
import { activitySidebarStore } from "./activitySidebarStore";

export function openActivityJob(ref: string, owner: string) {
  if (!isMobileViewport()) {
    workspaceStore.getState().openPane("transcript", { ref, parentRef: owner }, { slot: "secondary" });
    return;
  }
  activitySidebarStore.getState().close();
  openTranscript(ref, owner);
}

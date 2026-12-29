import { openTranscript } from "../../panes/session/transcript/openTranscript";
import { OVERVIEW_HISTORY_KEY } from "../routing";
import { isMobileViewport } from "../useIsMobile";
import { workspaceStore } from "../workspace";
import { activitySidebarStore } from "./activitySidebarStore";

export function openActivityJob(ref: string, owner: string) {
  if (!isMobileViewport()) {
    workspaceStore.getState().openPane("transcript", { ref, parentRef: owner }, { slot: "secondary" });
    return;
  }
  // A job has no route of its own. Hand the sheet's same-URL Back entry
  // to the log so dismissing the sheet cannot immediately pop the log too.
  const previous = window.history.state?.[OVERVIEW_HISTORY_KEY];
  const origin = workspaceStore.getState().focusedPaneId;
  activitySidebarStore.getState().close();
  openTranscript(ref, owner);
  const log = workspaceStore.getState().focusedPaneId;
  if (!previous || !log || log === origin || window.history.state?.[OVERVIEW_HISTORY_KEY] !== previous) return;
  const marker = `job:${log}`;
  window.history.replaceState({ ...window.history.state, [OVERVIEW_HISTORY_KEY]: marker }, "");
  watchJobReturn(log, origin, marker);
}

export function watchJobReturn(log: string, origin: string | null, marker: string) {
  // Native Back already consumed the entry. Toolbar Back moves focus first,
  // so consume it here only when returning directly to the invoking session.
  const unsubscribe = workspaceStore.subscribe(({ focusedPaneId }) => {
    if (focusedPaneId === log) return;
    unsubscribe();
    if (focusedPaneId === origin && window.history.state?.[OVERVIEW_HISTORY_KEY] === marker) {
      window.history.back();
    }
  });
}

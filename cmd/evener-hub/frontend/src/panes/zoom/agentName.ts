import { activitySidebarStore } from "../../shell/activitybar/activitySidebarStore";
import { chromeStore } from "../../shell/chromeStore";
import { activeAgentColumn, selectAgentColumn, workspaceStore } from "../../shell/workspace";
import { useSessionActivitySelector } from "../../stores/sessionActivity";

// The immutable caller-supplied label is distinct from the task displayed in
// the transcript. Reuse the column's activity lease, even on a restored route.
export function useAgentName(ref?: string | null): string | undefined {
  return useSessionActivitySelector(
    ref ?? null,
    "session",
    (snapshot) => snapshot?.context?.delegateName?.trim() || undefined,
  ).snapshot;
}

// A spine disappears on activation. Transfer keyboard focus to the new
// reading surface after React commits, including an already-selected agent.
export function focusAgentColumn(paneId: string, ref: string): void {
  selectAgentColumn(paneId, ref);
  if (workspaceStore.getState().focusedPaneId === paneId) activitySidebarStore.getState().selectOwner(ref);
  focusReadingSurface(paneId, ref);
}

export function focusReadingSurface(paneId: string, ref: string, restoring = false): void {
  const doc = chromeStore.getState().paneDocuments.get(paneId) ?? document;
  doc.defaultView?.requestAnimationFrame?.(() => {
    const target = doc.activeElement;
    if (restoring && target && target !== doc.body && !target.closest('[data-testid="rail"] [role="treeitem"]')) return;
    const state = workspaceStore.getState();
    const pane = state.panes.find((item) => item.id === paneId);
    if (!pane || state.focusedPaneId !== paneId || activeAgentColumn(pane) !== ref) return;
    const surface = Array.from(doc.querySelectorAll<HTMLElement>("[data-agent-pane]")).find(
      (column) => column.dataset.agentPane === paneId && column.dataset.scopeRef === ref,
    );
    if (surface && !surface.contains(doc.activeElement)) surface.focus({ preventScroll: true });
  });
}

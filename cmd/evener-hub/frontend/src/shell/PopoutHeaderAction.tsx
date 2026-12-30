import type { IDockviewHeaderActionsProps } from "dockview-core";
import { List } from "lucide-react";
import { IconButton, Menu, OpenIcon } from "../widgets";
import { useChromeStore } from "./chromeStore";
import { popOutPane } from "./paneActions";
import { workspaceStore } from "./workspace";

// PopoutHeaderAction is the desktop workspace's per-group "Pop out" affordance:
// a dockview right-header action that promotes the group's focused pane to a
// native popout window (popOutPane -> dockview addPopoutGroup -> the served
// same-origin /popout.html shell). DockHost is the only place it is wired, so
// it exists only on the desktop dockview host - the mobile StackHost has no
// group headers and never renders it.
//
// It is absent when there is no focused pane to pop out, and for a group that
// is already in its own popout (or a floating) window, where re-popping out is
// meaningless.
export function PopoutHeaderAction({ activePanel, location, panels = [] }: IDockviewHeaderActionsProps) {
  // Dockview does not recreate the menu when a newly opened log hydrates.
  const titles = useChromeStore((state) => state.paneTitles);
  if (!activePanel) return null;
  const canPop = location?.type !== "popout" && location?.type !== "floating";
  return (
    <>
      {panels.length > 1 && (
        <Menu
          variant="quiet"
          label={`Open tabs (${panels.length})`}
          icon={<List size={16} aria-hidden />}
          items={panels.map((panel) => ({
            id: panel.id,
            label: (panel.id === activePanel.id ? "✓ " : "") + (titles.get(panel.id) || panel.title || panel.id),
            onSelect: () => workspaceStore.getState().focusPane(panel.id),
          }))}
        />
      )}
      {canPop && (
        <IconButton
          label="Pop out"
          icon={<OpenIcon size={16} />}
          variant="quiet"
          size="sm"
          onClick={() => popOutPane(activePanel.id)}
        />
      )}
    </>
  );
}

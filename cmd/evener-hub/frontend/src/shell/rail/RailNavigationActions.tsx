import { IconButton } from "../../widgets";
import { iPhoneHost, tellIPhoneHost } from "../iPhoneHost";
import { navigationSearchTriggers, useDismissNavigationChrome } from "../navigationChrome";

import { navigate } from "../routing";
import { FINE_HOVER_POINTER_QUERY, useIsMobile, useMediaQuery } from "../useIsMobile";
import { useWorkspaceStore } from "../workspace";
import { GearIcon, HostGlyph, SearchIcon } from "./railIcons";

export function useOpenRailDestination() {
  const dismiss = useDismissNavigationChrome();
  return (action: "hubs" | "settings") => {
    if (action === "hubs") tellIPhoneHost({ type: "hubMenu" });
    else {
      dismiss?.();
      navigate("/settings");
    }
  };
}

export function RailNavigationActions() {
  const dismiss = useDismissNavigationChrome();
  const isMobile = useIsMobile();
  const fineHover = useMediaQuery(FINE_HOVER_POINTER_QUERY);
  const openRailDestination = useOpenRailDestination();
  const inSettings = useWorkspaceStore((state) =>
    state.panes.some((pane) => pane.id === state.focusedPaneId && pane.type === "settings"),
  );
  const showSearch = !isMobile || fineHover;
  return (
    <>
      {iPhoneHost() && (
        <IconButton
          label="Hubs on this iPhone"
          icon={<HostGlyph />}
          variant="quiet"
          size="md"
          onClick={() => openRailDestination("hubs")}
        />
      )}
      <IconButton
        data-testid="rail-settings"
        label="Settings"
        aria-current={inSettings ? "page" : undefined}
        icon={<GearIcon />}
        variant="quiet"
        size="md"
        onClick={() => openRailDestination("settings")}
      />
      {showSearch && (
        <IconButton
          data-testid="rail-search"
          data-search-trigger="true"
          ref={(button) => {
            if (button && dismiss) navigationSearchTriggers.set(button, dismiss);
          }}
          label="Search"
          title="Search sessions and commands"
          icon={<SearchIcon />}
          variant="quiet"
          size="md"
        />
      )}
    </>
  );
}

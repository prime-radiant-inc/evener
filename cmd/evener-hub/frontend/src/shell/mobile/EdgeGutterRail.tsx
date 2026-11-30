import type { Ref } from "react";
import { Chevron, IconButton } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { useOpenRailDestination } from "../rail/RailNavigationActions";
import { GearIcon, OverviewIcon, PlusIcon, SearchIcon, SidebarIcon } from "../rail/railIcons";
import styles from "./edgeGutterRail.module.css";

export type EdgeGutterEdge = "left" | "right";
export type EdgeGutterMode = "welcome" | "session" | "navigation" | "sessions-drawer" | "overview";

export interface EdgeGutterRailProps {
  edge: EdgeGutterEdge;
  mode: EdgeGutterMode;
  sessionsActive?: boolean;
  needsYou?: number;
  sessionsLabel?: "Sessions" | "Board";
  sessionsTestId?: string;
  sessionsRef?: Ref<HTMLButtonElement>;
  hidden?: boolean;
  onToggleSessions: () => void;
  onToggleOverview?: (opener?: HTMLElement) => void;
  onSearch?: (trigger?: HTMLElement) => void;
  onBack?: () => void;
  onNewSession?: () => void;
  onSettings?: () => void;
}

const CLASS = {
  rail: requireClass(styles.rail, "edgeGutterRail.module.css", "rail"),
  cluster: requireClass(styles.cluster, "edgeGutterRail.module.css", "cluster"),
};

const TOOLBAR_LABEL: Record<EdgeGutterMode, string> = {
  welcome: "Workspace actions",
  navigation: "Workspace actions",
  session: "Conversation actions",
  "sessions-drawer": "Sessions actions",
  overview: "Overview actions",
};

export function EdgeGutterRail({
  edge,
  mode,
  sessionsActive = mode === "sessions-drawer",
  needsYou = 0,
  sessionsLabel = "Sessions",
  sessionsTestId,
  sessionsRef,
  hidden,
  onToggleSessions,
  onToggleOverview,
  onSearch,
  onBack,
  onNewSession,
  onSettings,
}: EdgeGutterRailProps) {
  const openRailDestination = useOpenRailDestination();
  const handleSettings = onSettings ?? (() => openRailDestination("settings"));
  const overviewActive = mode === "overview";
  const showBadge = !sessionsActive && needsYou > 0;

  return (
    <div
      role="toolbar"
      aria-label={TOOLBAR_LABEL[mode]}
      aria-orientation="vertical"
      hidden={hidden}
      data-home-toolbar={edge}
      className={CLASS.rail}
    >
      <div className={CLASS.cluster}>
        {mode === "sessions-drawer" && onNewSession && (
          <IconButton label="New session" icon={<PlusIcon />} variant="quiet" onClick={onNewSession} />
        )}
        {(mode === "navigation" || mode === "session") && onBack && (
          <IconButton label="Back" icon={<Chevron direction="left" size={24} />} variant="quiet" onClick={onBack} />
        )}
        {(mode === "welcome" || mode === "navigation" || mode === "session") && onSearch && (
          <IconButton
            label="Search"
            icon={<SearchIcon />}
            variant="quiet"
            onClick={(event) => onSearch(event.currentTarget)}
          />
        )}
        {(mode === "session" || mode === "overview") && onToggleOverview && (
          <IconButton
            label="Overview"
            icon={<OverviewIcon />}
            variant={overviewActive ? "secondary" : "quiet"}
            aria-pressed={overviewActive}
            onClick={(event) => onToggleOverview(event.currentTarget)}
          />
        )}
        {mode === "sessions-drawer" && (
          <IconButton label="Settings" icon={<GearIcon />} variant="quiet" onClick={handleSettings} />
        )}
        <IconButton
          ref={sessionsRef}
          data-testid={sessionsTestId}
          label={showBadge ? `${sessionsLabel} (${needsYou} need attention)` : sessionsLabel}
          icon={<SidebarIcon />}
          variant={sessionsActive ? "secondary" : "quiet"}
          aria-pressed={sessionsActive}
          badge={showBadge ? { count: needsYou, tone: "attention" } : undefined}
          onClick={onToggleSessions}
        />
      </div>
    </div>
  );
}

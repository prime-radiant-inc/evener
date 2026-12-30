import { useSyncExternalStore } from "react";
import {
  clampSidebarWidth,
  DESKTOP_DUAL_SIDEBAR_CENTER_MIN,
  overviewWidthMin,
  sidebarWidthMin,
  usePrefsStore,
} from "../stores/prefs";
import { useActivitySidebarStore } from "./activitybar/activitySidebarStore";
import { useChromeStore } from "./chromeStore";
import { useMediaQuery } from "./useIsMobile";
import { presentedPanes, useWorkspaceStore } from "./workspace";

// A split shares the center evenly. Allow 380px for each pane. A
// deeper stack can collapse ancestors into its path control.
export const SPLIT_READING_WIDTH = 760;

function onResize(update: () => void) {
  window.addEventListener("resize", update);
  return () => window.removeEventListener("resize", update);
}

export function useDesktopEdges() {
  const documents = useChromeStore((s) => s.paneDocuments);
  const split = useWorkspaceStore((s) =>
    presentedPanes(s.panes).some((p) => p.type === "sessionZoom" && (documents.get(p.id) ?? document) === document),
  );
  const width = usePrefsStore((s) => clampSidebarWidth(s.sidebarWidth));
  // Give a docked Overview space before reserving a permanent rail.
  // Opening the rail temporarily never changes either transcript's width.
  const overviewOpen = useActivitySidebarStore((s) => s.open);
  const readingWidth = split
    ? SPLIT_READING_WIDTH + (overviewOpen ? overviewWidthMin() : 0)
    : DESKTOP_DUAL_SIDEBAR_CENTER_MIN + overviewWidthMin();
  const viewport = useSyncExternalStore(
    onResize,
    () => window.innerWidth,
    () => Infinity,
  );
  // A split may borrow space from the rail without changing its saved width.
  const dockWidth = split ? Math.min(width, Math.max(sidebarWidthMin(), viewport - readingWidth)) : width;
  const overlayRail = useMediaQuery(`(max-width: ${dockWidth + readingWidth - 1}px)`);
  return { split, overlayRail, dockWidth };
}

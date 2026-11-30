import { createContext, type ReactNode, useContext, useEffect, useLayoutEffect, useRef } from "react";
import { Sheet, type SheetDismissControl } from "../../widgets";
import { EvenerMark } from "../EvenerMark";
import { NavigationChromeProvider } from "../navigationChrome";
import { RailNavigationActions } from "../rail/RailNavigationActions";
import { RailCreateActionProvider } from "../rail/railHeaderAction";
import { SidebarIcon } from "../rail/railIcons";
import { useWorkspaceStore } from "../workspace";
import { IPhoneSessionsToolbar } from "./IPhoneSessionsToolbar";
import styles from "./MobilePanel.module.css";

const LEADING_SESSIONS_DISMISS: SheetDismissControl = {
  placement: "leading",
  icon: <SidebarIcon />,
  label: "Hide Sessions",
};

const TRAILING_SESSIONS_DISMISS: SheetDismissControl = {
  placement: "trailing",
  icon: <SidebarIcon />,
  label: "Hide Sessions",
};

// Live open state read inside OverlayPanel's frozen exit subtree so the inner
// reading surface plays slideLeft's closing animation and the modal gutter
// hands back to the workspace gutter on frame 0 of closing.
const DrawerOpenContext = createContext(true);

function DrawerSlideSurface({ children }: { children: ReactNode }) {
  const drawerOpen = useContext(DrawerOpenContext);
  return (
    <div className={styles.drawerSurface} data-motion={drawerOpen ? "open" : "closing"}>
      {children}
    </div>
  );
}

function DrawerEdgeGutter({ children }: { children: ReactNode }) {
  const drawerOpen = useContext(DrawerOpenContext);
  return drawerOpen ? children : null;
}

// With compactHeader, the first tabbable child is the filter searchbox; park
// initial focus on the labelled dialog once the portaled sheet mounts so
// opening on iOS does not summon the virtual keyboard while keeping Escape/Tab
// restoration intact.
function CompactHeaderFocus({
  active,
  anchorRef,
}: {
  active: boolean;
  anchorRef: { current: HTMLSpanElement | null };
}) {
  useLayoutEffect(() => {
    if (!active) return;
    const panel = anchorRef.current?.closest<HTMLElement>('[role="dialog"]');
    if (panel && !panel.contains(document.activeElement)) {
      panel.focus({ preventScroll: true });
    }
  }, [active, anchorRef]);
  return null;
}

function DrawerSystemToolbar({
  panelAnchor,
  onClose,
}: {
  panelAnchor: { current: HTMLSpanElement | null };
  onClose: () => void;
}) {
  const drawerOpen = useContext(DrawerOpenContext);
  if (!drawerOpen) return null;
  return <IPhoneSessionsToolbar mode="list" panelAnchor={panelAnchor} onToggle={onClose} />;
}

export interface MobilePanelProps {
  rail: ReactNode;
  open: boolean;
  onClose: () => void;
  onOpen?: () => void;
  onSearch?: () => void;
  toolbarEdge?: "system" | null;
  edgeGutter?: ReactNode;
  compactHeader?: boolean;
  dismissPlacement?: "leading" | "trailing";
}

export function MobilePanel({
  rail,
  open,
  onClose,
  onOpen,
  onSearch,
  toolbarEdge,
  edgeGutter,
  compactHeader = false,
  dismissPlacement = "leading",
}: MobilePanelProps) {
  const panelAnchor = useRef<HTMLSpanElement>(null);
  const focusedPaneId = useWorkspaceStore((s) => s.focusedPaneId);
  const showHeaderDismiss = !edgeGutter && !compactHeader;

  const prevFocusedIdRef = useRef(focusedPaneId);
  const prevOpenRef = useRef(open);
  useEffect(() => {
    if (open && prevOpenRef.current !== open) prevFocusedIdRef.current = focusedPaneId;
    prevOpenRef.current = open;
    if (open && prevFocusedIdRef.current !== focusedPaneId) onClose();
    prevFocusedIdRef.current = focusedPaneId;
  }, [focusedPaneId, open, onClose]);

  const hasEdgeGutter = edgeGutter !== undefined;
  const suppressRailCreate = hasEdgeGutter || compactHeader;
  const railContent = <RailCreateActionProvider value={suppressRailCreate}>{rail}</RailCreateActionProvider>;
  const drawerContent = (
    <>
      {compactHeader && (
        <div className={styles.compactBrandBar}>
          <EvenerMark testId="drawer-mark" />
          <span className={styles.compactBrandTitle} aria-hidden="true">
            Sessions
          </span>
        </div>
      )}
      {railContent}
    </>
  );
  const panelClassName = [
    styles.singleScrollPanel,
    toolbarEdge === "system" && styles.system,
    compactHeader && styles.compactHeader,
    hasEdgeGutter && styles.gutterHost,
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <NavigationChromeProvider value={onClose}>
      <DrawerOpenContext.Provider value={open}>
        <Sheet
          side="left"
          open={open}
          onClose={onClose}
          title="Sessions"
          hideHeader={compactHeader}
          headerLeading={compactHeader ? undefined : <EvenerMark testId="drawer-mark" />}
          dismissControl={
            showHeaderDismiss
              ? dismissPlacement === "trailing"
                ? TRAILING_SESSIONS_DISMISS
                : LEADING_SESSIONS_DISMISS
              : undefined
          }
          headerActions={compactHeader ? undefined : <RailNavigationActions />}
          size="wide"
          panelClassName={panelClassName}
          bodyClassName={styles.flushBody}
        >
          <span ref={panelAnchor} hidden />
          <CompactHeaderFocus active={open && compactHeader} anchorRef={panelAnchor} />
          {toolbarEdge === "system" && <DrawerSystemToolbar panelAnchor={panelAnchor} onClose={onClose} />}
          {hasEdgeGutter ? (
            <>
              <DrawerSlideSurface>{drawerContent}</DrawerSlideSurface>
              <DrawerEdgeGutter>{edgeGutter}</DrawerEdgeGutter>
            </>
          ) : (
            drawerContent
          )}
        </Sheet>
      </DrawerOpenContext.Provider>
      {toolbarEdge === "system" && !open && onOpen && (
        <IPhoneSessionsToolbar
          key="launcher"
          mode="launcher"
          panelAnchor={panelAnchor}
          onToggle={onOpen}
          onSearch={onSearch}
        />
      )}
    </NavigationChromeProvider>
  );
}

import { createContext, type ReactNode, useContext, useEffect, useLayoutEffect, useRef } from "react";
import { Sheet, type SheetDismissControl } from "../../widgets";
import { NavigationChromeProvider } from "../navigationChrome";
import { RailCreateButton } from "../rail/RailCreateButton";
import { RailNavigationActions } from "../rail/RailNavigationActions";
import { RailCreateActionProvider } from "../rail/railHeaderAction";
import { SidebarIcon } from "../rail/railIcons";
import { navigate } from "../routing";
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

export interface MobilePanelProps {
  rail: ReactNode;
  open: boolean;
  onClose: () => void;
  onOpen?: () => void;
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
  toolbarEdge,
  edgeGutter,
  compactHeader = false,
  dismissPlacement = "leading",
}: MobilePanelProps) {
  const panelAnchor = useRef<HTMLSpanElement>(null);
  const footerHostRef = useRef<HTMLDivElement>(null);
  const focusedPaneId = useWorkspaceStore((s) => s.focusedPaneId);
  const showFooterCreate = !edgeGutter && !compactHeader;

  const prevFocusedIdRef = useRef(focusedPaneId);
  const prevOpenRef = useRef(open);
  useEffect(() => {
    if (open && prevOpenRef.current !== open) prevFocusedIdRef.current = focusedPaneId;
    prevOpenRef.current = open;
    if (open && prevFocusedIdRef.current !== focusedPaneId) onClose();
    prevFocusedIdRef.current = focusedPaneId;
  }, [focusedPaneId, open, onClose]);

  // With compactHeader, the first tabbable child is the filter searchbox; park
  // initial focus on the labelled dialog so opening on iOS does not summon the
  // virtual keyboard while keeping Escape/Tab restoration intact.
  useLayoutEffect(() => {
    if (!open || !compactHeader) return;
    const panel = panelAnchor.current?.closest<HTMLElement>('[role="dialog"]');
    if (panel && !panel.contains(document.activeElement)) {
      panel.focus({ preventScroll: true });
    }
  }, [open, compactHeader]);

  const hasEdgeGutter = edgeGutter !== undefined;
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
          dismissControl={
            showFooterCreate
              ? dismissPlacement === "trailing"
                ? TRAILING_SESSIONS_DISMISS
                : LEADING_SESSIONS_DISMISS
              : undefined
          }
          headerActions={compactHeader ? undefined : <RailNavigationActions />}
          footer={
            showFooterCreate ? (
              <div ref={footerHostRef} className={styles.drawerFooter}>
                <RailCreateButton
                  containerRef={footerHostRef}
                  onCreate={() => {
                    onClose();
                    navigate("/new");
                  }}
                />
              </div>
            ) : undefined
          }
          size="wide"
          panelClassName={panelClassName}
          bodyClassName={styles.flushBody}
        >
          <span ref={panelAnchor} hidden />
          {hasEdgeGutter ? (
            <>
              <DrawerSlideSurface>
                <RailCreateActionProvider value={true}>{rail}</RailCreateActionProvider>
              </DrawerSlideSurface>
              <DrawerEdgeGutter>{edgeGutter}</DrawerEdgeGutter>
            </>
          ) : (
            <RailCreateActionProvider value={true}>{rail}</RailCreateActionProvider>
          )}
        </Sheet>
      </DrawerOpenContext.Provider>
      {toolbarEdge === "system" && (open || onOpen) && (
        <IPhoneSessionsToolbar
          key={open ? "list" : "launcher"}
          mode={open ? "list" : "launcher"}
          panelAnchor={panelAnchor}
          onToggle={open ? onClose : (onOpen ?? onClose)}
        />
      )}
    </NavigationChromeProvider>
  );
}

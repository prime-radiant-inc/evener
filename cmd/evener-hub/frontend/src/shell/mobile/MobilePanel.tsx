import { type ReactNode, useEffect, useLayoutEffect, useRef } from "react";
import { Sheet } from "../../widgets";
import { NavigationChromeProvider } from "../navigationChrome";
import { RailNavigationActions } from "../rail/RailNavigationActions";
import { useWorkspaceStore } from "../workspace";
import { IPhoneSessionsToolbar } from "./IPhoneSessionsToolbar";
import styles from "./MobilePanel.module.css";

export interface MobilePanelProps {
  rail: ReactNode;
  open: boolean;
  onClose: () => void;
  onOpen?: () => void;
  toolbarEdge?: "left" | "right" | "system" | null;
  edgeGutter?: ReactNode;
  compactHeader?: boolean;
}

export function MobilePanel({
  rail,
  open,
  onClose,
  onOpen,
  toolbarEdge,
  edgeGutter,
  compactHeader = false,
}: MobilePanelProps) {
  const panelAnchor = useRef<HTMLSpanElement>(null);
  const focusedPaneId = useWorkspaceStore((s) => s.focusedPaneId);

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

  const panelClassName = [
    styles.singleScrollPanel,
    toolbarEdge === "system" && styles.system,
    compactHeader && styles.compactHeader,
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <NavigationChromeProvider value={onClose}>
      <Sheet
        side="left"
        open={open}
        onClose={onClose}
        title="Sessions"
        hideHeader={compactHeader}
        headerActions={compactHeader ? undefined : <RailNavigationActions />}
        size="wide"
        panelClassName={panelClassName}
        bodyClassName={styles.flushBody}
      >
        <span ref={panelAnchor} hidden />
        {rail}
        {edgeGutter}
      </Sheet>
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

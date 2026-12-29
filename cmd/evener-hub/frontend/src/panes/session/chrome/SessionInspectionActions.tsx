// The main session hosts one desktop toggle, even while inspecting an agent.
// The footer counters and breadcrumb still target specific conversations.
import { Check, ChevronDown } from "lucide-react";
import { useLayoutEffect, useRef } from "react";
import { create } from "zustand";
import {
  activitySidebarOpenFor,
  activitySidebarStore,
  useActivitySidebarOpenFor,
  useActivitySidebarStore,
} from "../../../shell/activitybar/activitySidebarStore";
import { openSearchPaletteFromTrigger } from "../../../shell/palette/paletteController";
import { usePaneDocument } from "../../../shell/paneDocument";
import { usePaneVisible } from "../../../shell/paneVisibility";
import { OverviewIcon, SearchIcon } from "../../../shell/rail/railIcons";
import { useIsMobile } from "../../../shell/useIsMobile";
import { useWorkspaceStore, workspaceStore } from "../../../shell/workspace";
import { Button, IconButton, Menu } from "../../../widgets";
import { requestFindInSession } from "../find/findRequest";
import styles from "./overviewToggle.module.css";

export function openSessionOverview(
  sessionRef: string,
  paneId: string | undefined,
  _isMobile: boolean,
  opener?: HTMLElement,
): void {
  // Toggle only a sidebar already scoped to this session; opening it
  // from another session re-scopes rather than closing it under the reader.
  if (activitySidebarOpenFor(sessionRef)) {
    activitySidebarStore.getState().close();
    return;
  }
  if (paneId) workspaceStore.getState().focusPane(paneId);
  activitySidebarStore.getState().openFor(sessionRef, undefined, opener, paneId);
}

function FindInSessionButton({
  sessionRef,
  paneId,
  variant,
}: {
  sessionRef: string;
  paneId?: string;
  variant: "quiet" | "secondary";
}) {
  return (
    <IconButton
      label="Find in session"
      icon={<SearchIcon />}
      variant={variant}
      data-pane-id={paneId}
      onClick={() => requestFindInSession(sessionRef, { target: paneId })}
    />
  );
}

// Track rendered headers, not all open tabs. A file tab or detached
// inspector must leave the main conversation's toggle available.
const useInspectorHeader = create<{
  main?: string;
  inspector?: { paneId: string; sessionRef: string; ownerName?: string };
}>(() => ({}));

export function DesktopOverviewButton({
  sessionRef,
  paneId,
  ownerName,
}: {
  sessionRef: string;
  paneId?: string;
  ownerName?: string;
}) {
  const overviewOpen = useActivitySidebarStore((s) => s.open);
  const ownerRef = useActivitySidebarStore((s) => (s.open ? s.ref : s.dismissed?.ref));
  const trigger = useRef<HTMLButtonElement>(null);
  const paneDocument = usePaneDocument();
  const visible = usePaneVisible() && paneDocument === document;
  const secondary = useWorkspaceStore((s) => s.panes.find((p) => p.id === paneId)?.slot === "secondary");
  const { main, inspector } = useInspectorHeader();
  useLayoutEffect(() => {
    if (!visible || !paneId) return;
    if (!secondary) {
      useInspectorHeader.setState({ main: paneId });
      return () => {
        if (useInspectorHeader.getState().main === paneId) useInspectorHeader.setState({ main: undefined });
      };
    }
    useInspectorHeader.setState({ inspector: { paneId, sessionRef, ownerName } });
    return () => {
      if (useInspectorHeader.getState().inspector?.paneId === paneId)
        useInspectorHeader.setState({ inspector: undefined });
    };
  }, [visible, secondary, paneId, sessionRef, ownerName]);
  if (!visible || (secondary && main)) return null;
  // The dock focuses the main pane on pointer-down, before this control
  // receives its click. Use the explicit conversation selection instead.
  const primary = { sessionRef, paneId, ownerName };
  const split = inspector && !secondary && inspector.sessionRef !== sessionRef;
  const target = split && ownerRef !== sessionRef ? inspector : primary;
  const title = (entry: { sessionRef: string; ownerName?: string }) =>
    entry.ownerName && entry.ownerName !== entry.sessionRef ? entry.ownerName : entry === primary ? "Session" : "Agent";
  const name = title(target);
  const action = overviewOpen ? "Hide Overview" : "Show Overview";
  const label = split ? `${action} for ${name}` : action;
  function open(entry: { sessionRef: string; paneId?: string }) {
    const sidebar = activitySidebarStore.getState();
    const tab = sidebar.dismissed?.ref === entry.sessionRef ? sidebar.dismissed.tab : undefined;
    sidebar.openFor(entry.sessionRef, tab, trigger.current ?? undefined, entry.paneId);
  }
  const props = {
    ref: trigger,
    title: label,
    "data-overview-toggle": "",
    "data-session-overview-ref": target.sessionRef,
    "data-pane-id": paneId,
    "aria-pressed": overviewOpen,
    onClick: () => {
      if (overviewOpen) activitySidebarStore.getState().close();
      else open(target);
    },
  };
  if (!split) return <IconButton {...props} label={label} icon={<OverviewIcon />} variant="quiet" />;
  return (
    <div className={styles.split} data-open={overviewOpen}>
      <Button {...props} variant="quiet" size="sm" aria-label={label}>
        <OverviewIcon />
        <span className={styles.toggle}>{target === primary ? "Main" : name}</span>
      </Button>
      <Menu
        icon={<ChevronDown size={14} />}
        label="Choose Overview target"
        variant="quiet"
        items={[primary, inspector].map((entry) => ({
          id: entry.sessionRef,
          label: title(entry),
          icon: entry === target ? <Check size={14} /> : undefined,
          onSelect: () => open(entry),
        }))}
      />
    </div>
  );
}

export function MobileOverviewButton({ sessionRef, paneId }: { sessionRef: string; paneId?: string }) {
  const overviewOpen = useActivitySidebarOpenFor(sessionRef);
  return (
    <IconButton
      label="Overview"
      icon={
        <span data-session-overview-ref={sessionRef} data-pane-id={paneId}>
          <OverviewIcon />
        </span>
      }
      variant={overviewOpen ? "secondary" : "quiet"}
      aria-pressed={overviewOpen}
      onClick={(event) => openSessionOverview(sessionRef, paneId, true, event.currentTarget)}
    />
  );
}

export function SessionInspectionActions({
  sessionRef,
  paneId,
  singlePane = false,
  ownerName,
}: {
  sessionRef: string;
  paneId?: string;
  singlePane?: boolean;
  ownerName?: string;
}) {
  const isMobile = useIsMobile();
  if (isMobile) {
    return (
      <>
        {singlePane ? (
          <FindInSessionButton sessionRef={sessionRef} paneId={paneId} variant="quiet" />
        ) : (
          <IconButton
            label="Search"
            icon={<SearchIcon />}
            variant="quiet"
            data-pane-id={paneId}
            onClick={(event) => openSearchPaletteFromTrigger(event.currentTarget)}
          />
        )}
        <MobileOverviewButton sessionRef={sessionRef} paneId={paneId} />
      </>
    );
  }
  return (
    <>
      <FindInSessionButton sessionRef={sessionRef} paneId={paneId} variant="quiet" />
      <DesktopOverviewButton sessionRef={sessionRef} paneId={paneId} ownerName={ownerName} />
    </>
  );
}

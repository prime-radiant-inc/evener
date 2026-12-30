// SessionMenu: THE session "⋯" menu, shared by the session pane's chrome
// and the sidebar rail row (2026-08-05-unified-session-context-menu-design).
// One component owns the item list, the grouping separators, and every
// dialog (Rename / Shut down / Delete / PinSectionPicker - Task 4 adds the
// last two); each render site maps its own data source into the normalized
// props and owns its mutation side effects behind SessionMenuActions.
//
// Failure convention: the ADAPTER toasts (Rail's runAction, the chrome's
// own try/catch) and the rejected promise propagates back here, so a failed
// confirm leaves the dialog open with the confirm button re-enabled; only
// success closes it. Slash-command actions (goal/aside/compact/clear) are
// deliberately NOT here - the command palette owns those.
//
// Turn verbs (Stop/Steer) are the one composer-owned exception: Stop is
// available here at every width, including while a draft occupies its inline
// slot. Steer moves here below the composer's phone-width boundary rather
// than wrapping below the status row. Only the composer's row mounts pass
// them (the engaged inline chrome and the phone's collapsed-row menu, which
// is the phone's only session menu while the composer rests; SessionChrome
// gates the footer and rail mounts out), so rail rows and the notLoaded
// menu mount never see them. They lead the menu in their own
// group - a turn running away on a phone is the most time-critical thing
// this menu can act on.

import type { NavigationSessionSummary } from "@evener/appwire-client";
import Archive from "lucide-react/icons/archive";
import ArchiveRestore from "lucide-react/icons/archive-restore";
import Octagon from "lucide-react/icons/octagon";
import OctagonX from "lucide-react/icons/octagon-x";
import PanelRight from "lucide-react/icons/panel-right";
import PencilLine from "lucide-react/icons/pencil-line";
import Pin from "lucide-react/icons/pin";
import PinOff from "lucide-react/icons/pin-off";
import Power from "lucide-react/icons/power";
import Search from "lucide-react/icons/search";
import SlidersHorizontal from "lucide-react/icons/sliders-horizontal";
import SteeringWheel from "lucide-react/icons/steering-wheel";
import Trash2 from "lucide-react/icons/trash-2";
import { type ChangeEvent, useEffect, useState } from "react";
import { Button, ConfirmDialog, Dialog, FormRow, Input, Menu, type MenuEntry } from "../../widgets";
import { PinSectionPicker } from "../rail/PinSectionPicker";
import { MoreIcon } from "../rail/railIcons";
import { isTopLevelSession } from "../rail/sessionKind";
import { useAsyncConfirm } from "../useAsyncConfirm";
import { ForceStopDialog } from "./ForceStopDialog";

export type PinTarget = { section_id: string } | { section_name: string };
export interface NavigationSessionModel {
  ref: string;
  title: string;
  host_id: string;
  session_id: string;
  kind: string;
  failure?: NavigationSessionSummary["failure"];
  top_level?: boolean;
  tier?: string;
  pin_section_id?: string;
  /** The row's delete also removes its delegated child transcripts. */
  deletes_children?: boolean;
}
type PinSectionInfo = { id: string; name: string; member_count: number };

export interface SessionMenuActions {
  onOpenOverview(): void;
  onRename(name: string): Promise<void>;
  onShutdown(): Promise<void>;
  onForceStop?(): Promise<void>;
  onPin(target: PinTarget, section?: PinSectionInfo): Promise<void>;
  onUnpin(): Promise<void>;
  onToggleArchive(): Promise<void>;
  onDelete(): Promise<void>;
}

/** One composer turn verb. The menu owns the item's id and label ("Stop" /
 * "Steer", the same words the row buttons carry when wide); the caller owns
 * what a press does and whether it is pressable right now. */
export interface SessionMenuTurnVerb {
  onSelect(): void;
  disabled?: boolean;
}

/** The turn verbs offered in their own leading group. Absent on every mount
 * but the composer's chrome (see the header comment). */
export interface SessionMenuTurnVerbs {
  stop?: SessionMenuTurnVerb;
  steer?: SessionMenuTurnVerb;
}

export interface SessionMenuProps {
  sessionRef: string;
  paneId?: string;
  title: string;
  triggerLabel: string; // sr-only trigger name: "Session actions" / `Actions for ${title}`
  canRename: boolean;
  canShutdown: boolean;
  stopped: boolean;
  session?: NavigationSessionModel;
  /** Ordinary session headers own Overview; rail and non-header menus retain it. */
  showOverview?: boolean;
  overviewOpen: boolean;
  overviewLabel?: string; // e.g. "Overview · 2 active"; defaults to "Overview"
  /** Pane-only action. Rail/sidebar callers omit it. */
  onOpenVerbosity?: () => void;
  /** Pane-only action: opens Find in the pane's conversation. */
  onFind?: () => void;
  /** Composer-only turn verbs (see the header comment). Rail/sidebar and
   * menu-only callers omit them. */
  turnVerbs?: SessionMenuTurnVerbs;
  actions: SessionMenuActions;
  triggerTabIndex?: number; // -1 inside rail rows (roving tabindex contract)
  /** Called with true while any of this menu's dialogs is open, and false
   * when the last one closes or the menu unmounts with one open. */
  onDialogOpenChange?: (open: boolean) => void;
}

const checked = (label: string, open: boolean) => (open ? `${label} ✓` : label);

export function SessionMenu({
  sessionRef,
  paneId,
  title,
  triggerLabel,
  canRename,
  canShutdown,
  stopped,
  session,
  showOverview = true,
  overviewOpen,
  overviewLabel,
  onOpenVerbosity,
  onFind,
  turnVerbs,
  actions,
  triggerTabIndex,
  onDialogOpenChange,
}: SessionMenuProps) {
  const { busy, run } = useAsyncConfirm();
  const [renameOpen, setRenameOpen] = useState(false);
  const [renameValue, setRenameValue] = useState("");
  const [shutdownOpen, setShutdownOpen] = useState(false);
  const [forceStopOpen, setForceStopOpen] = useState(false);
  const [pickerOpen, setPickerOpen] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);

  // A host that may tear this menu down (a list that moves its row) is told
  // while one of the menu's dialogs is open, so it can leave the row in place
  // until the reader is done with it.
  const dialogOpen = renameOpen || shutdownOpen || forceStopOpen || pickerOpen || deleteOpen;
  useEffect(() => {
    if (!dialogOpen || !onDialogOpenChange) return;
    onDialogOpenChange(true);
    return () => onDialogOpenChange(false);
  }, [dialogOpen, onDialogOpenChange]);

  // Organization actions are decisions about a top-level navigation row;
  // nested and remote rows retain the exact legacy restrictions.
  const organizationEligible = session !== undefined && session.top_level !== false && isTopLevelSession(session);
  const deleteEligible = organizationEligible && session.host_id === "local";

  // Groups joined by separators: inspection / organize / destructive. Both
  // separators always render because Rename and Shut down are always present;
  // the eligible-only items slot into their groups without orphaning a rule.
  const inspectionItems: MenuEntry[] = showOverview
    ? [
        {
          id: "overview",
          icon: <PanelRight size={16} />,
          label: checked(overviewLabel ?? "Overview", overviewOpen),
          onSelect: actions.onOpenOverview,
        },
      ]
    : [];
  if (onFind) {
    inspectionItems.push({ id: "find", icon: <Search size={16} />, label: "Find in session…", onSelect: onFind });
  }
  if (onOpenVerbosity) {
    inspectionItems.push({
      id: "verbosity",
      icon: <SlidersHorizontal size={16} />,
      label: "Conversation display…",
      onSelect: onOpenVerbosity,
    });
  }
  const organizeItems: MenuEntry[] = [
    {
      id: "rename",
      icon: <PencilLine size={16} />,
      label: "Rename",
      disabled: !canRename,
      onSelect: () => {
        setRenameValue(title);
        setRenameOpen(true);
      },
    },
  ];
  if (organizationEligible) {
    organizeItems.push(
      session?.pin_section_id
        ? {
            id: "unpin",
            icon: <PinOff size={16} />,
            label: "Unpin",
            onSelect: () => void actions.onUnpin().catch(() => undefined),
          }
        : { id: "pin", icon: <Pin size={16} />, label: "Pin this session…", onSelect: () => setPickerOpen(true) },
      {
        id: "archive",
        icon: session?.tier === "archived" ? <ArchiveRestore size={16} /> : <Archive size={16} />,
        label: session?.tier === "archived" ? "Unarchive" : "Archive",
        onSelect: () => void actions.onToggleArchive().catch(() => undefined),
      },
    );
  }
  const destructiveItems: MenuEntry[] = [
    {
      id: "shutdown",
      icon: <Power size={16} />,
      label: "Shut down",
      disabled: !canShutdown,
      onSelect: () => setShutdownOpen(true),
    },
  ];
  if (actions.onForceStop) {
    destructiveItems.push({
      id: "force-stop",
      icon: <OctagonX size={16} />,
      danger: true,
      label: "Force shutdown…",
      onSelect: () => setForceStopOpen(true),
    });
  }
  if (deleteEligible && stopped) {
    destructiveItems.push({
      id: "delete",
      icon: <Trash2 size={16} />,
      danger: true,
      label: "Delete…",
      onSelect: () => setDeleteOpen(true),
    });
  }
  // The turn verbs' own group, leading the menu (the header comment says
  // why). Rendered only when the caller offered one; its separator goes with
  // it so the menu's item count stays what non-composer callers see.
  const turnItems: MenuEntry[] = [];
  if (turnVerbs?.stop) {
    turnItems.push({
      id: "turn-stop",
      icon: <Octagon size={16} />,
      danger: true,
      label: "Stop",
      disabled: turnVerbs.stop.disabled,
      onSelect: turnVerbs.stop.onSelect,
    });
  }
  if (turnVerbs?.steer) {
    turnItems.push({
      id: "turn-steer",
      icon: <SteeringWheel size={16} />,
      label: "Steer",
      disabled: turnVerbs.steer.disabled,
      onSelect: turnVerbs.steer.onSelect,
    });
  }
  if (turnItems.length > 0) {
    turnItems.push({ kind: "separator", id: "sep-turn" });
  }
  const items: MenuEntry[] = [
    ...turnItems,
    ...inspectionItems,
    { kind: "separator", id: "sep-organize" },
    ...organizeItems,
    { kind: "separator", id: "sep-destructive" },
    ...destructiveItems,
  ];

  return (
    <>
      <Menu
        variant="quiet"
        triggerTabIndex={triggerTabIndex}
        icon={
          <span data-session-actions-ref={sessionRef} data-pane-id={paneId}>
            <MoreIcon />
          </span>
        }
        label={triggerLabel}
        items={items}
      />

      <Dialog
        open={renameOpen}
        onClose={() => setRenameOpen(false)}
        title="Rename session"
        footer={
          <>
            <Button variant="quiet" onClick={() => setRenameOpen(false)}>
              Cancel
            </Button>
            <Button
              variant="primary"
              onClick={() =>
                void run(
                  () => actions.onRename(renameValue.trim()),
                  () => setRenameOpen(false),
                )
              }
              disabled={busy || !renameValue.trim()}
            >
              Rename
            </Button>
          </>
        }
      >
        <FormRow label="Name" htmlFor={`session-menu-rename-${sessionRef}`}>
          <Input
            id={`session-menu-rename-${sessionRef}`}
            value={renameValue}
            onChange={(e: ChangeEvent<HTMLInputElement>) => setRenameValue(e.target.value)}
          />
        </FormRow>
      </Dialog>

      <ConfirmDialog
        open={shutdownOpen}
        title="Shut down this session?"
        confirmLabel="Shut down"
        busy={busy}
        onConfirm={() => void run(actions.onShutdown, () => setShutdownOpen(false))}
        onCancel={() => setShutdownOpen(false)}
      >
        <p>The agent process for this session will stop. You can still read the transcript afterward.</p>
      </ConfirmDialog>

      {actions.onForceStop && (
        <ForceStopDialog open={forceStopOpen} onClose={() => setForceStopOpen(false)} onConfirm={actions.onForceStop} />
      )}

      <ConfirmDialog
        open={deleteOpen}
        title="Delete session?"
        confirmLabel="Delete"
        busy={busy}
        onConfirm={() => void run(actions.onDelete, () => setDeleteOpen(false))}
        onCancel={() => setDeleteOpen(false)}
      >
        <p>
          {session?.deletes_children
            ? `Permanently delete "${title}" and all of its delegated child transcripts? This cannot be undone.`
            : `Permanently delete "${title}"? This removes its transcript and cannot be undone.`}
        </p>
      </ConfirmDialog>

      {/* The picker reports its own assign errors inline; SessionMenu closes
          it only once onPin resolves - the same close-on-success contract as
          the async-confirm hook above. */}
      {pickerOpen && session && (
        <PinSectionPicker
          session={session as never}
          onAssign={async (target, section) => {
            await actions.onPin(target, section);
            setPickerOpen(false);
          }}
          onClose={() => setPickerOpen(false)}
        />
      )}
    </>
  );
}

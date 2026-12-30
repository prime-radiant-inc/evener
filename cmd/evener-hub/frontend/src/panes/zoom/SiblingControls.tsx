import { type SessionDelegate, statedIntentOf } from "@evener/appwire-client";
import { ArrowLeftRight, ArrowUp, ListPlus, Users } from "lucide-react";
import { type KeyboardEvent as ReactKeyboardEvent, type ReactNode, useEffect, useRef } from "react";
import { canUseAgentShortcut } from "../../keybindings/dispatcher";
import { activitySidebarStore } from "../../shell/activitybar/activitySidebarStore";
import { selectSessionSummary } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { usePrefsStore } from "../../stores/prefs";
import { useSessionActivity } from "../../stores/sessionActivity";
import { Button, Chevron, IconButton, Select } from "../../widgets";
import { openTranscript } from "../session/transcript/openTranscript";
import { enterAgentCascade } from "./actions";
import { useAgentName } from "./agentName";
import styles from "./zoom.module.css";

function label(row: SessionDelegate): string {
  return row.name?.trim() || statedIntentOf(row) || row.task || row.delegateId;
}

// This is one parent's direct collection, not the full activity subtree.
// Only the readable column leases it. Keep the server's order so the arrows
// and picker follow the Agents list, including completed siblings.
export function useSiblingControls(
  paneId: string,
  parentRef: string | null,
  ref: string,
  canonicalRef?: string,
  navigate?: (ref: string, parent: string) => void,
) {
  const { snapshot, loadMore } = useSessionActivity(parentRef, "session", "delegates");
  const brackets = usePrefsStore((s) => s.characterKeyTriggers);
  const collection = snapshot?.delegates;
  const rows = collection?.rows ?? [];
  const index = rows.findIndex((row) => row.childRef === ref || row.childRef === canonicalRef);
  const current = rows[index];
  const more = collection?.hasMore ? (
    <IconButton
      label="Load more siblings"
      title="Load more siblings"
      variant="quiet"
      size="sm"
      disabled={collection.loading}
      icon={<ListPlus size={16} />}
      onClick={() => void loadMore("delegates")}
    />
  ) : null;
  if (!parentRef || !current || rows.length < 2) return more ? { controls: more } : {};
  const previous = rows[index - 1] ?? (collection?.complete ? rows.at(-1) : undefined);
  const next = rows[index + 1] ?? (collection?.complete ? rows[0] : undefined);

  function open(row: SessionDelegate | undefined) {
    if (!row || row === current || !parentRef) return;
    activitySidebarStore.getState().switchSibling(ref, row.childRef, () => {
      if (navigate) navigate(row.childRef, parentRef);
      else enterAgentCascade(row, paneId, parentRef);
    });
  }

  function onKeyDown(event: ReactKeyboardEvent<HTMLElement> | KeyboardEvent) {
    if (event.ctrlKey || event.altKey || event.metaKey || event.shiftKey || !["[", "]"].includes(event.key)) return;
    if (!brackets || !canUseAgentShortcut("nativeEvent" in event ? event.nativeEvent : event)) return;
    const target = event.key === "[" ? previous : next;
    if (!target) return;
    event.preventDefault();
    open(target);
  }

  const controls = (
    <nav aria-label="Sibling agents" className={styles.siblings}>
      {previous && (
        <IconButton
          variant="quiet"
          size="sm"
          label={`Previous sibling: ${label(previous)}`}
          aria-keyshortcuts={brackets ? "[" : undefined}
          title={`Previous sibling · ${label(previous)}${brackets ? "  [" : ""}`}
          onClick={() => open(previous)}
          icon={<Chevron direction="left" size={16} />}
        />
      )}
      <span className={styles.switchPicker} title="Switch sibling agent">
        <ArrowLeftRight size={16} aria-hidden className={styles.switchGlyph} />
        <span className={styles.switchControl}>
          <Select
            variant="quiet"
            ariaLabel="Switch agent"
            readout="Switch agent"
            value={current.delegateId}
            onChange={(event) => open(rows.find((row) => row.delegateId === event.target.value))}
            options={rows.map((row) => ({
              value: row.delegateId,
              label: label(row) + (row.terminal ? " · finished" : ""),
            }))}
          />
        </span>
      </span>
      {next && (
        <IconButton
          variant="quiet"
          size="sm"
          label={`Next sibling: ${label(next)}`}
          aria-keyshortcuts={brackets ? "]" : undefined}
          title={`Next sibling · ${label(next)}${brackets ? "  ]" : ""}`}
          onClick={() => open(next)}
          icon={<Chevron direction="right" size={16} />}
        />
      )}
      {more}
    </nav>
  );
  return { controls, onKeyDown };
}

export function MobileAgentBar({
  sessionRef,
  parentRef,
  canonicalRef,
  paneId,
  openParent,
  actions,
}: {
  sessionRef: string;
  parentRef: string;
  canonicalRef?: string;
  paneId: string;
  openParent: () => void;
  actions: ReactNode;
}) {
  const parentName = useAgentName(parentRef);
  const parentTitle = useNavigationStore((state) => selectSessionSummary(parentRef, state)?.title);
  const parent = parentName || parentTitle;
  const name = parent ? `Parent · ${parent}` : "Parent";
  const { controls, onKeyDown } = useSiblingControls(paneId, parentRef, sessionRef, canonicalRef, openTranscript);
  const navigation = useRef<HTMLElement>(null);
  // The transcript and footer are separate slots of this phone conversation.
  useEffect(() => {
    const pane = navigation.current?.closest<HTMLElement>("[data-pane-scaffold-root]");
    if (!pane || !onKeyDown) return;
    pane.addEventListener("keydown", onKeyDown);
    return () => pane.removeEventListener("keydown", onKeyDown);
  }, [onKeyDown]);
  return (
    <nav ref={navigation} className={styles.mobileSiblings} aria-label="Agent navigation">
      <Button
        variant="quiet"
        data-agent-parent=""
        onClick={openParent}
        aria-description="This session is managed by another agent."
        title={name}
      >
        <ArrowUp size={17} aria-hidden />
        <span className={styles.parent}>{name}</span>
      </Button>
      {controls}
      <IconButton
        variant="quiet"
        label="All agents"
        title="All agents"
        onClick={(event) => activitySidebarStore.getState().openFor(sessionRef, "agents", event.currentTarget, paneId)}
        icon={<Users size={18} aria-hidden />}
      />
      {actions}
    </nav>
  );
}

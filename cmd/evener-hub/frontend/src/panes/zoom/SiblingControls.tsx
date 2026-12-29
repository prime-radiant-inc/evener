import { type SessionDelegate, statedIntentOf } from "@evener/appwire-client";
import { ArrowLeftRight, ArrowUp, Users } from "lucide-react";
import type { KeyboardEvent, ReactNode } from "react";
import { activitySidebarStore } from "../../shell/activitybar/activitySidebarStore";
import { selectSessionSummary } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { useSessionActivity } from "../../stores/sessionActivity";
import { Chevron } from "../../widgets";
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
  const { snapshot } = useSessionActivity(parentRef, "session", "delegates");
  const collection = snapshot?.delegates;
  const rows = collection?.rows ?? [];
  const index = rows.findIndex((row) => row.childRef === ref || row.childRef === canonicalRef);
  const current = rows[index];
  const previous = rows[(index + rows.length - 1) % rows.length];
  const next = rows[(index + 1) % rows.length];
  if (!parentRef || !current || !previous || !next || rows.length < 2) return {};

  function open(row: SessionDelegate | undefined) {
    if (!row || row === current || !parentRef) return;
    activitySidebarStore.getState().switchSibling(ref, row.childRef, () => {
      if (navigate) navigate(row.childRef, parentRef);
      else enterAgentCascade(row, paneId, parentRef);
    });
  }

  function onKeyDown(event: KeyboardEvent<HTMLElement>) {
    if (
      event.defaultPrevented ||
      event.ctrlKey ||
      event.altKey ||
      event.metaKey ||
      event.shiftKey ||
      event.nativeEvent.isComposing ||
      !["[", "]"].includes(event.key)
    )
      return;
    if (
      (event.target as HTMLElement).closest(
        'input,textarea,select,[contenteditable="true"],[role="textbox"],[role="dialog"]',
      )
    )
      return;
    event.preventDefault();
    event.stopPropagation();
    open(event.key === "[" ? previous : next);
  }

  const controls = (
    <nav aria-label="Sibling agents" className={styles.siblings}>
      <button
        type="button"
        aria-label={`Previous sibling: ${label(previous)}`}
        aria-keyshortcuts="["
        title={`Previous sibling · ${label(previous)}  [`}
        onClick={() => open(previous)}
      >
        <Chevron direction="left" size={16} />
      </button>
      <label title="Switch sibling agent">
        <ArrowLeftRight size={16} aria-hidden className={styles.switchGlyph} />
        <span aria-hidden="true">Switch agent</span>
        <Chevron direction="down" size={13} />
        <select
          aria-label="Switch agent"
          value={current.delegateId}
          onChange={(event) => open(rows.find((row) => row.delegateId === event.target.value))}
        >
          {rows.map((row) => (
            <option key={row.delegateId} value={row.delegateId}>
              {label(row)}
              {row.terminal ? " · finished" : ""}
            </option>
          ))}
        </select>
      </label>
      <button
        type="button"
        aria-label={`Next sibling: ${label(next)}`}
        aria-keyshortcuts="]"
        title={`Next sibling · ${label(next)}  ]`}
        onClick={() => open(next)}
      >
        <Chevron direction="right" size={16} />
      </button>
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
  const name = parentName || parentTitle || "Parent";
  const { controls } = useSiblingControls(paneId, parentRef, sessionRef, canonicalRef, openTranscript);
  return (
    <div className={styles.mobileSiblings} role="group" aria-label="Agent navigation">
      <button
        type="button"
        className={styles.parent}
        onClick={openParent}
        aria-label="Open parent"
        aria-description={name}
        title={name}
      >
        <ArrowUp size={17} aria-hidden />
        <span>{name}</span>
      </button>
      {controls}
      <button
        type="button"
        aria-label="All agents"
        title="All agents"
        onClick={(event) => activitySidebarStore.getState().openFor(sessionRef, "agents", event.currentTarget, paneId)}
      >
        <Users size={18} aria-hidden />
      </button>
      {actions}
    </div>
  );
}

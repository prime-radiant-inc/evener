import type { ThreadModel } from "@evener/appwire-client";
import { canReadSharedNotes, canWriteSharedNotes, isSessionResting } from "@evener/appwire-client";
import { useEffect, useRef } from "react";
import {
  blurHumanNote,
  editHumanNote,
  focusHumanNote,
  type HumanNoteDraft,
  syncHumanNote,
  unmountHumanNote,
  useHumanNoteDraft,
} from "../../../stores/humanNoteDrafts";
import { EmptyState, InlineNotice, Textarea } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./notespanel.module.css";
import { PanelSection } from "./PanelSection";

/** A note carries content only when something survives trimming. The
 * collapsed summary and the expanded body must judge emptiness the same
 * way, or a whitespace-only note reads "Add a note…" collapsed while
 * expanding shows a blank paragraph. */
export function hasNoteText(text: string): boolean {
  return text.trim() !== "";
}

/** What a session that can't take notes shows as your note: words that differ
 * from the saved note, and why they are unsaved, else the saved note. A draft
 * emptied of words has nothing to read, so the saved note stays. The collapsed
 * summary and the expanded body both read this, so they agree. */
export function readOnlyHumanNote(
  draft: HumanNoteDraft | undefined,
  savedNote: string,
): { text: string; error: string | null; unsaved: boolean } {
  if (!draft?.dirty || draft.text === savedNote) return { text: savedNote, error: null, unsaved: false };
  return { text: hasNoteText(draft.text) ? draft.text : savedNote, error: draft.error, unsaved: isUnsaved(draft) };
}

/** Whether words the person has left are only in this browser: their save waits
 * for the session, or closing the panel scheduled none. */
function isUnsaved(draft: HumanNoteDraft | undefined): boolean {
  return !!draft?.dirty && draft.focusOwners.size === 0 && draft.timer === undefined && draft.submitted === undefined;
}

export interface NotesPanelBodyProps {
  sessionRef: string;
  model: ThreadModel;
  compact?: boolean;
  editorRef?: React.Ref<HTMLTextAreaElement>;
}

const CLASS = {
  editorGroup: requireClass(styles.editorGroup, "notespanel.module.css", "editorGroup"),
  prose: requireClass(styles.prose, "notespanel.module.css", "prose"),
};

// The human note's save status line: exactly one of saving / saved / error /
// unsaved / idle-hint / nothing. The idle-wake copy names the steering-carrier cost
// before the save (design spec §Wire RPCs), mirroring the composer; it shows
// persistently while idle rather than only mid-save so the cost is visible
// before any typing begins.
function HumanStatus({
  saving,
  saved,
  error,
  unsaved,
  idleWake,
}: {
  saving: boolean;
  saved: boolean;
  error: string | null;
  unsaved: boolean;
  idleWake: boolean;
}) {
  if (saving) {
    return <InlineNotice data-testid="shared-notes-saving">Saving…</InlineNotice>;
  }
  if (error !== null) {
    return (
      <InlineNotice tone="danger" data-testid="shared-notes-error">
        {error}
      </InlineNotice>
    );
  }
  if (saved) {
    return <InlineNotice data-testid="shared-notes-saved">Saved</InlineNotice>;
  }
  if (unsaved) {
    return <InlineNotice data-testid="shared-notes-unsaved">Not saved yet.</InlineNotice>;
  }
  if (idleWake) {
    return (
      <InlineNotice live="off" data-testid="shared-notes-idle-wake">
        Saving will wake the agent.
      </InlineNotice>
    );
  }
  return null;
}

export function NotesPanelBody({ sessionRef, model, editorRef, compact }: NotesPanelBodyProps) {
  const owner = useRef(Symbol("notes editor"));
  const state = useHumanNoteDraft(sessionRef);
  const draft = state?.text ?? model.humanNote;
  const saving = !!state?.submitted && !state.error;
  const saved = state?.saved ?? false;
  const error = state?.error ?? null;
  // Editability here tracks the store's own write gate: rendering controls that
  // setHumanNote would refuse leaves dead affordances.
  const live = canWriteSharedNotes(model);
  const idleWake = live && isSessionResting(model.status.type);
  useEffect(() => {
    syncHumanNote(sessionRef, model.humanNote);
  }, [sessionRef, model.humanNote]);
  useEffect(() => {
    const id = owner.current;
    if (!live || !model.capabilities.sharedNotes) {
      unmountHumanNote(sessionRef, id);
      return;
    }
    // Close-without-blur keeps the draft and invents no save; a timer from an
    // actual earlier blur survives this unmount and still fires.
    return () => unmountHumanNote(sessionRef, id);
  }, [sessionRef, live, model.capabilities.sharedNotes]);

  // Rule 1 of the ordered display rule: capability unset hides the panel
  // body entirely. After the hooks above (Rules of Hooks).
  if (!canReadSharedNotes(model)) return null;

  const readOnly = readOnlyHumanNote(state, model.humanNote);
  const hasContent = hasNoteText(readOnly.text) || hasNoteText(model.agentNote);

  return (
    <div data-testid="shared-notes-section">
      <PanelSection title={compact ? "Notes" : "Your note"}>
        {live ? (
          <div className={CLASS.editorGroup}>
            <div data-testid="shared-notes-editor">
              <Textarea
                ref={editorRef}
                value={draft}
                onChange={(event) => editHumanNote(sessionRef, event.target.value)}
                onFocus={() => focusHumanNote(sessionRef, owner.current)}
                onBlur={() => blurHumanNote(sessionRef, owner.current)}
                aria-label="Human note"
                placeholder={compact ? "Share a note with the agent…" : "Make a note…"}
                autoGrow
                minLines={compact ? 3 : 4}
                fill
              />
            </div>
            <HumanStatus saving={saving} saved={saved} error={error} unsaved={isUnsaved(state)} idleWake={idleWake} />
          </div>
        ) : hasNoteText(readOnly.text) ? (
          <div className={CLASS.editorGroup}>
            <p className={CLASS.prose} data-testid="shared-notes-human">
              {readOnly.text}
            </p>
            <HumanStatus
              saving={false}
              saved={false}
              error={readOnly.error}
              unsaved={readOnly.unsaved}
              idleWake={false}
            />
          </div>
        ) : null}
      </PanelSection>
      {(hasNoteText(model.agentNote) || (live && !compact)) && (
        <PanelSection title={compact ? "From the agent" : "Agent"}>
          {hasNoteText(model.agentNote) ? (
            <p className={CLASS.prose} data-testid="shared-notes-agent">
              {model.agentNote}
            </p>
          ) : (
            <div data-testid="shared-notes-agent-empty">
              <EmptyState size="compact" title="No agent note yet" />
            </div>
          )}
        </PanelSection>
      )}
      {!live && !hasContent && (
        <PanelSection title="Notes">
          <EmptyState size="compact" title="No shared notes" />
        </PanelSection>
      )}
    </div>
  );
}

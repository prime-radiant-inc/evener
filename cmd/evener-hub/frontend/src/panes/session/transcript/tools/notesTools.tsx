// notes_agent_set descriptor: the agent's whiteboard update. The row keeps
// the shared housekeeping words ("Updated its note" / "Cleared its note" -
// appwire-client/typescript/housekeepingSteps.ts, the same words the phone and
// run lines use) by inheriting the default summary; this descriptor owns only
// the expanded body, which shows the whiteboard instead of the generic raw
// JSON dump of `{intent, note}` and the "Agent note recorded." confirmation.
//
// The canonical note is the tool result's State (agent/session_tools_notes.go
// returns State{"agentNote": stored}) - the server-normalized value the Notes
// panel shows. The call's `note` argument is the fallback for a live call
// before its result, and for a transcript from a daemon that predates the
// state. `intent` is the shared work-tool argument the registry injects into
// every registered tool and the session promotes into the call event's
// Description; the row already leads with it, so the body renders it only
// when it disagrees with the row or the row has none.

import type { ItemModel } from "@evener/appwire-client";
import { clip, parseArgs, str } from "@evener/appwire-client";
import type { ReactNode } from "react";
import { CodeBlock } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { statedIntentOf } from "../ToolRow";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import { TOOL_BODY_MAX_CHARS } from "./bodies";
import styles from "./notestools.module.css";

const CLASS = {
  field: requireClass(styles.field, "notestools.module.css", "field"),
  label: requireClass(styles.label, "notestools.module.css", "label"),
  note: requireClass(styles.note, "notestools.module.css", "note"),
  prose: requireClass(styles.prose, "notestools.module.css", "prose"),
  output: requireClass(styles.output, "notestools.module.css", "output"),
};

// What the body renders for one item, decided once so the body and hasBody
// answer from the same rules (a row never offers a disclosure that opens to
// nothing).
interface NotesParts {
  // The whiteboard text, when there is one. A known-empty note is the
  // clearing request and renders nothing.
  noteText: string | undefined;
  intentText: string | undefined;
  leftovers: Record<string, unknown>;
  // Untouched argument text when it decoded to no fields at all (malformed
  // JSON, or not an object - parseArgs degrades both to an empty map), so the
  // body never hides evidence the generic renderer would show.
  rawArgs: string | undefined;
  // The tool's confirmation, only when no note was known: a rendered note is
  // the update, and a cleared note is already its own row summary.
  output: string | undefined;
}

// The stored note, when the result carried the tool's own state object.
function storedNote(raw: unknown): string | undefined {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) return undefined;
  const value = (raw as Record<string, unknown>).agentNote;
  return typeof value === "string" ? value : undefined;
}

function computeParts(item: Pick<ItemModel, "argumentsJSON" | "description" | "output" | "raw">): NotesParts {
  const args = parseArgs(item.argumentsJSON);
  const rawNote = storedNote(item.raw);
  const argNote = str(args, "note");
  const noteKnown = rawNote !== undefined || argNote !== undefined;
  const note = rawNote ?? argNote ?? "";
  const noteText = note.trim() === "" ? undefined : note;

  const intent = str(args, "intent");
  const trimmedIntent = intent?.trim();
  const intentText =
    trimmedIntent !== undefined && trimmedIntent !== "" && trimmedIntent !== statedIntentOf(item) ? intent : undefined;

  const consumed = new Set<string>();
  if (argNote !== undefined) consumed.add("note");
  if (intent !== undefined) consumed.add("intent");
  // A null-prototype accumulator, the same __proto__-key guard compactContext
  // uses: a key literally named __proto__ stays an own property.
  const leftovers: Record<string, unknown> = Object.create(null);
  for (const [key, value] of Object.entries(args)) {
    if (consumed.has(key)) continue;
    leftovers[key] = value;
  }

  return {
    noteText,
    intentText,
    leftovers,
    rawArgs:
      item.argumentsJSON !== undefined && item.argumentsJSON.trim() !== "" && Object.keys(args).length === 0
        ? item.argumentsJSON
        : undefined,
    output: noteKnown ? undefined : item.output || undefined,
  };
}

// Items are immutable snapshots; a weak memo keeps the row's hasBody call
// (every render) and the expanded body on one parse.
const partsMemo = new WeakMap<object, NotesParts>();

function notesParts(item: Pick<ItemModel, "argumentsJSON" | "description" | "output" | "raw">): NotesParts {
  const cached = partsMemo.get(item);
  if (cached !== undefined) return cached;
  const parts = computeParts(item);
  partsMemo.set(item, parts);
  return parts;
}

function Field({ label, section, children }: { label: string; section: string; children: ReactNode }) {
  return (
    <div className={CLASS.field} data-section={section}>
      <div className={CLASS.label}>{label}</div>
      {children}
    </div>
  );
}

function NotesAgentSetBody({ item }: ToolRenderProps) {
  const { noteText, intentText, leftovers, rawArgs, output } = notesParts(item);
  return (
    <div>
      {rawArgs !== undefined && (
        <section aria-label="Tool call arguments">
          <CodeBlock text={rawArgs} copyLabel="Copy arguments" fold={false} />
        </section>
      )}
      {intentText !== undefined && (
        <Field label="Intent" section="intent">
          <p className={CLASS.prose}>{intentText}</p>
        </Field>
      )}
      {noteText !== undefined && (
        <p className={CLASS.note} data-testid="whiteboard-note">
          {clip(noteText, TOOL_BODY_MAX_CHARS)}
        </p>
      )}
      {Object.keys(leftovers).length > 0 && (
        <section aria-label="Additional arguments">
          <CodeBlock text={JSON.stringify(leftovers, null, 2)} copyLabel="Copy arguments" fold={false} />
        </section>
      )}
      {output !== undefined && <p className={CLASS.output}>{output}</p>}
    </div>
  );
}

registerToolRenderer({
  match: "notes_agent_set",
  // Writing ink for the whiteboard; the pencil is the existing kind, so no
  // widget API change.
  icon: "edit",
  body: NotesAgentSetBody,
  hasBody(item) {
    const { noteText, intentText, leftovers, rawArgs, output } = notesParts(item);
    return (
      noteText !== undefined ||
      intentText !== undefined ||
      rawArgs !== undefined ||
      Object.keys(leftovers).length > 0 ||
      output !== undefined
    );
  },
});

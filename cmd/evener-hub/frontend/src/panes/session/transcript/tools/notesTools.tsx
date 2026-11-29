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
import { clip, isPlainObject, parseArgs, prettyJSON, str } from "@evener/appwire-client";
import { CodeBlock, Markdown } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { hasNoteText } from "../../chrome/NotesPanel";
import { MCPToolArguments } from "../MCPToolArguments";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import { TOOL_BODY_MAX_CHARS } from "./bodies";
import styles from "./notestools.module.css";
import { Field, intentTextOf, leftoverArgs, rawArgsText, weakMemo } from "./toolFields";

const CLASS = {
  note: requireClass(styles.note, "notestools.module.css", "note"),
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
  hasBody: boolean;
}

// The stored note, when the result carried the tool's own state object.
function storedNote(raw: unknown): string | undefined {
  return isPlainObject(raw) ? str(raw, "agentNote") : undefined;
}

function computeParts(item: Pick<ItemModel, "argumentsJSON" | "description" | "output" | "raw">): NotesParts {
  const args = parseArgs(item.argumentsJSON);
  const rawNote = storedNote(item.raw);
  const argNote = str(args, "note");
  const noteKnown = rawNote !== undefined || argNote !== undefined;
  const note = rawNote ?? argNote ?? "";
  const intent = str(args, "intent");

  const consumed = new Set<string>();
  if (argNote !== undefined) consumed.add("note");
  // The intent key is consumed whether its value rendered here or already
  // rides the row's intent line - either way it must not also land in the
  // additional-arguments block. A wrong-typed (non-string) intent stays
  // unconsumed and surfaces there.
  if (intent !== undefined) consumed.add("intent");

  // The server normalizes a whitespace-only note to the empty (clearing)
  // value, and the Notes panel judges emptiness with the same predicate.
  const noteText = hasNoteText(note) ? note : undefined;
  const intentText = intentTextOf(item, intent);
  const leftovers = leftoverArgs(args, consumed);
  const rawArgs = rawArgsText(item.argumentsJSON, args);
  const output = outputToPaint(item.output, noteKnown);

  return {
    noteText,
    intentText,
    leftovers,
    rawArgs,
    output,
    hasBody:
      noteText !== undefined ||
      intentText !== undefined ||
      rawArgs !== undefined ||
      Object.keys(leftovers).length > 0 ||
      output !== undefined,
  };
}

// The routine confirmation repeats what the note already says, so a known
// note hides it. The registry appends its repetition nudge after a blank line
// when the agent makes the same call again (agent/internal/tool/breaker.go's
// appendIntervention), and that diagnostic stays painted.
function outputToPaint(output: string | undefined, noteKnown: boolean): string | undefined {
  if (output === undefined || output === "") return undefined;
  if (!noteKnown) return output;
  const cut = output.indexOf("\n\n");
  if (cut < 0) return undefined;
  return output.slice(cut + 2).trim() || undefined;
}

const notesParts = weakMemo(computeParts);

// What the expanded body paints beyond the error line, so Find can land on
// it: the argument blocks, the note (stored or argument), a differing intent,
// and the output when it is painted at all (an unknown note's confirmation, or
// the repetition nudge a known note keeps).
function notesBodyTexts(item: Pick<ItemModel, "argumentsJSON" | "description" | "output" | "raw">): readonly string[] {
  const { noteText, intentText, leftovers, rawArgs, output } = notesParts(item);
  const texts: string[] = [];
  if (rawArgs !== undefined) texts.push(prettyJSON(rawArgs) ?? rawArgs);
  if (intentText !== undefined) texts.push(clip(intentText, TOOL_BODY_MAX_CHARS));
  if (noteText !== undefined) texts.push(clip(noteText, TOOL_BODY_MAX_CHARS));
  if (Object.keys(leftovers).length > 0) texts.push(JSON.stringify(leftovers, null, 2));
  if (output !== undefined) texts.push(output);
  return texts;
}

function NotesAgentSetBody({ item, live }: ToolRenderProps) {
  const { noteText, intentText, leftovers, rawArgs, output } = notesParts(item);
  return (
    <div>
      {rawArgs !== undefined && <MCPToolArguments item={item} live={live} />}
      {intentText !== undefined && (
        <Field label="Intent" section="intent">
          <Markdown source={clip(intentText, TOOL_BODY_MAX_CHARS)} />
        </Field>
      )}
      {noteText !== undefined && (
        <section aria-label="Agent note">
          <p className={CLASS.note} data-testid="whiteboard-note">
            {clip(noteText, TOOL_BODY_MAX_CHARS)}
          </p>
        </section>
      )}
      {Object.keys(leftovers).length > 0 && (
        <section aria-label="Additional arguments">
          <CodeBlock text={JSON.stringify(leftovers, null, 2)} copyLabel="Copy arguments" fold={false} />
        </section>
      )}
      {output !== undefined && <div>{output}</div>}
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
    return notesParts(item).hasBody;
  },
  bodyTexts: notesBodyTexts,
});

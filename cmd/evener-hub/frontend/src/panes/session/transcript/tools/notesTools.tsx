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
import { agentNoteBody, clip, noteLeft, paintedJSONText, TOOL_BODY_MAX_CHARS } from "@evener/appwire-client";
import { CodeBlock, Markdown } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { MCPToolArguments } from "../MCPToolArguments";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import styles from "./notestools.module.css";
import { Field, weakMemo } from "./toolFields";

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
  // The arguments neither the note nor the intent consumes; absent when there
  // are none.
  leftovers: Record<string, unknown> | undefined;
  // Untouched argument text the body paints when it would otherwise show
  // nothing (a failed call's arguments), or that decoded to no fields at all
  // (malformed JSON, or not an object), so the body never hides evidence the
  // generic renderer would show.
  rawArgs: string | undefined;
  // The tool's confirmation, only when no note was known: a rendered note is
  // the update, and a cleared note is already its own row summary.
  output: string | undefined;
  hasBody: boolean;
}

function computeParts(item: Pick<ItemModel, "argumentsJSON" | "description" | "output" | "error" | "raw">): NotesParts {
  // The note the body shows, the call's intent when the row's line does not
  // already say it, and the arguments neither consumes: one decision the
  // row's words and the phone's evidence read too (the shared agentNoteBody),
  // so no surface can tell another story.
  const noteBody = agentNoteBody(item);
  const rawArgs = noteBody.rawArguments;
  const leftovers = noteBody.leftovers;

  return {
    noteText: noteBody.note,
    intentText: noteBody.intent,
    leftovers,
    rawArgs,
    output: noteBody.output,
    hasBody:
      noteBody.note !== undefined ||
      noteBody.intent !== undefined ||
      rawArgs !== undefined ||
      leftovers !== undefined ||
      noteBody.output !== undefined,
  };
}

const notesParts = weakMemo(computeParts);

// What the expanded body paints beyond the error line, so Find can land on
// it: the argument blocks, the note (stored or argument), a differing intent,
// and the output when it is painted at all (an unknown note's confirmation, or
// the repetition nudge a known note keeps).
function notesBodyTexts(
  item: Pick<ItemModel, "argumentsJSON" | "description" | "output" | "error" | "raw">,
): readonly string[] {
  const { noteText, intentText, leftovers, rawArgs, output } = notesParts(item);
  const texts: string[] = [];
  if (rawArgs !== undefined) texts.push(paintedJSONText(rawArgs));
  if (intentText !== undefined) texts.push(clip(intentText, TOOL_BODY_MAX_CHARS));
  if (noteText !== undefined) texts.push(clip(noteText, TOOL_BODY_MAX_CHARS));
  if (leftovers !== undefined) texts.push(JSON.stringify(leftovers, null, 2));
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
      {leftovers !== undefined && (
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
    // An outlined row whose note is unknown keeps its disclosure: opening it is
    // what fetches the body. A known cleared note has nothing to fetch.
    return (item.bodyOmitted === true && noteLeft(item) === undefined) || notesParts(item).hasBody;
  },
  bodyTexts: notesBodyTexts,
});

registerToolRenderer({
  match: "notes_read",
  icon: "file",
  body(props) {
    const { item } = props;
    return (
      <>
        {item.output && <CodeBlock text={item.output} copyLabel="Copy output" fold={false} />}
        {item.argumentsJSON?.trim() && (
          <details className={styles.details} open={!item.output}>
            <summary>Arguments</summary>
            <MCPToolArguments {...props} />
          </details>
        )}
      </>
    );
  },
});

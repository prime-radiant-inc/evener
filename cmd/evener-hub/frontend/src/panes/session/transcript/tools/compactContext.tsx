// compact_context descriptor: the agent's request to fold its own older
// history into a summary checkpoint (agent/session_tools_compact.go). The
// row's summary stays the shared housekeeping words
// (appwire-client/typescript/housekeepingSteps.ts) so the web row, the
// native tray and run lines keep saying the same thing; this descriptor
// owns only the expanded body, which pretty-prints the request's own fields
// where the raw default renderer dumped them as JSON. Field ground truth:
// note_to_self, compaction_instructions and the reload_skills selection come
// from the tool's schema; `intent` is the shared work-tool argument the
// registry injects into every registered tool
// (agent/internal/tool/registry.go's WithIntentParameter) which the session
// promotes into the call event's Description at emit
// (agent/session_tools.go's toolStartDescription) - the row already leads
// with it, so the body renders it only when the row is not already showing
// it.

import type { ItemModel } from "@evener/appwire-client";
import {
  clip,
  intentTextOf,
  leftoverArgs,
  parseArgs,
  rawArgumentsText,
  str,
  TOOL_BODY_MAX_CHARS,
} from "@evener/appwire-client";
import { CodeBlock, Markdown } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { MCPToolArguments } from "../MCPToolArguments";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import { WriteFileBody } from "./bodies";
import styles from "./compactcontext.module.css";
import { Field, weakMemo } from "./toolFields";

const CLASS = {
  skills: requireClass(styles.skills, "compactcontext.module.css", "skills"),
};

// The reload_skills selection, or undefined when it renders nothing here:
// absent and null both mean "no selection" (the tool distinguishes a
// present-but-empty array, which asks for a compaction and reloads none,
// from an absent/null selection - session_tools_compact.go), and a
// wrong-typed value falls through to the additional-arguments block.
function reloadSkillsOf(args: Record<string, unknown>): string[] | undefined {
  const raw = args.reload_skills;
  if (raw === undefined || raw === null) return undefined;
  if (!Array.isArray(raw) || !raw.every((name) => typeof name === "string")) return undefined;
  return raw;
}

// What the body renders for one item, decided once: the body and the
// descriptor's hasBody answer from the same rules, so a row never offers a
// disclosure that opens to nothing.
interface CompactContextParts {
  intentText: string | undefined;
  noteText: string | undefined;
  instructionsText: string | undefined;
  skills: string[] | undefined;
  leftovers: Record<string, unknown>;
  // The untouched argument text when it decoded to no fields at all
  // (malformed JSON, or well-formed but not an object - parseArgs degrades
  // both to an empty map): the raw evidence the generic renderer shows, so
  // the body keeps showing it rather than hiding the call's only content.
  rawArgs: string | undefined;
  output: string | undefined;
  hasBody: boolean;
}

function computeParts(item: Pick<ItemModel, "argumentsJSON" | "description" | "output">): CompactContextParts {
  const args = parseArgs(item.argumentsJSON);
  const note = str(args, "note_to_self");
  const instructions = str(args, "compaction_instructions");
  const skills = reloadSkillsOf(args);
  const intent = str(args, "intent");

  // Everything the pretty blocks did not consume: keys outside the tool's
  // schema, and known keys whose values came in the wrong type (a
  // non-string note or instructions, a reload_skills that is not an array
  // of strings). A null is absent-shaped rather than wrong-typed for
  // reload_skills alone (the tool's documented no-selection); any other
  // null-valued key lands here too, because the default renderer's raw dump
  // shows it and this body must never be less honest.
  const consumed = new Set<string>();
  if (note !== undefined) consumed.add("note_to_self");
  if (instructions !== undefined) consumed.add("compaction_instructions");
  if (skills !== undefined) consumed.add("reload_skills");
  // The intent key is consumed whether its value rendered here or already
  // rides the row's intent line - either way it must not also land in the
  // additional-arguments block. A wrong-typed (non-string) intent stays
  // unconsumed and surfaces there.
  if (intent !== undefined) consumed.add("intent");
  const leftovers = leftoverArgs(args, consumed, (key, value) => key === "reload_skills" && value === null);

  const intentText = intentTextOf(item, intent);
  // An empty-string note is the tool's clearing request and renders nothing;
  // a whitespace-only note is a real pinned note (session_tools_compact.go
  // pins any non-empty string), so it renders like any other.
  const noteText = note || undefined;
  const instructionsText = instructions || undefined;
  const rawArgs = rawArgumentsText(item.argumentsJSON, args);
  const output = item.output || undefined;
  return {
    intentText,
    noteText,
    instructionsText,
    skills,
    leftovers,
    rawArgs,
    output,
    hasBody:
      intentText !== undefined ||
      noteText !== undefined ||
      instructionsText !== undefined ||
      skills !== undefined ||
      Object.keys(leftovers).length > 0 ||
      rawArgs !== undefined ||
      output !== undefined,
  };
}

const compactContextParts = weakMemo(computeParts);

function CompactContextBody({ item, live }: ToolRenderProps) {
  const { intentText, noteText, instructionsText, skills, leftovers, rawArgs } = compactContextParts(item);
  return (
    <div>
      {rawArgs !== undefined && <MCPToolArguments item={item} live={live} />}
      {noteText !== undefined && (
        <Field label="Note to self" section="note">
          <Markdown source={clip(noteText, TOOL_BODY_MAX_CHARS)} />
        </Field>
      )}
      {instructionsText !== undefined && (
        <Field label="Compaction instructions" section="instructions">
          <Markdown source={clip(instructionsText, TOOL_BODY_MAX_CHARS)} />
        </Field>
      )}
      {skills !== undefined && (
        <Field label="Skills to reload" section="skills">
          <div className={CLASS.skills} data-empty={skills.length > 0 ? undefined : "true"}>
            {skills.length > 0 ? skills.join(", ") : "None."}
          </div>
        </Field>
      )}
      {intentText !== undefined && (
        <Field label="Intent" section="intent">
          <Markdown source={clip(intentText, TOOL_BODY_MAX_CHARS)} />
        </Field>
      )}
      {Object.keys(leftovers).length > 0 && (
        <section aria-label="Additional arguments">
          <CodeBlock text={JSON.stringify(leftovers, null, 2)} copyLabel="Copy arguments" fold={false} />
        </section>
      )}
      {/* The tool's own prediction sentence, as plain text: the shared
          confirmation-body shape write_file and memory_delete use
          (bodies.tsx's WriteFileBody), which renders nothing for an empty
          output. */}
      <WriteFileBody item={item} live={live} />
    </div>
  );
}

registerToolRenderer({
  match: "compact_context",
  icon: "fold",
  body: CompactContextBody,
  // A row whose body would render nothing offers no disclosure that opens
  // to nothing: the live note-clearing call (no fields, no leftovers, no
  // output yet). A settled call carries the tool's own sentence, so it
  // keeps the expandable body, and a failed call is never bodyless
  // (ToolCallItem).
  hasBody(item) {
    return compactContextParts(item).hasBody;
  },
});

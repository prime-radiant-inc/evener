// What the session's housekeeping tools did, in both clients: the agent's
// note, the session notes, the link list, the goal, a context compaction, the
// model list, evener's own records, and a delegate's report to its parent.
// Each is told from the call's arguments and, where they can't say, from what
// the tool printed. The words speak of the agent in the third person ("its
// note"), as a reader watching it sees it.
//
// Ground truth: agent/session_tools_notes.go (notes_agent_set, notes_read,
// urls_add, urls_remove), session_tools_goal.go (update_goal, "No goal is
// active…" when none was set, and "The goal for this session is already
// terminal…" when already terminal), session_tools_compact.go (compact_context, and
// "Note cleared. No compaction requested." when an empty note asks for no
// compaction; an empty note with compaction instructions still schedules one
// and prints "Note cleared. A compaction will run…"),
// internal/tool/definitions.go (model_list's cursor, doctor_evener's command
// and selector), and session_tools_communicate.go (communicate's end_turn).
// A session that renames its result tool (SessionConfig.ResultToolName) shows
// that tool's calls in the generic words, since only "communicate" is known
// here.

import type { ItemModel } from "./model";
import { isPlainObject } from "./plainObject";
import type { StepWords } from "./stepWords";
import { capitalized, intentTextOf, leftoverArgs, nonblank, parseArgs, rawArgumentsText, str } from "./toolCallText";

/** The parts of a housekeeping step its words read. */
export type HousekeepingStep = Pick<ItemModel, "argumentsJSON" | "output" | "error" | "raw">;

type StepArgs = Pick<HousekeepingStep, "argumentsJSON">;

// A housekeeping tool's words. Its action is what it did, as a run's line
// says it ("updated its note once"), and actionFor names the one other thing
// a call can do instead (clear a note). A step's line starts from the same
// phrase, capitalized (did), and says more where the call can, so a step and
// its run's line never disagree.
interface HousekeepingTool {
  action: string;
  actionFor?: (step: HousekeepingStep) => string | undefined;
  words: (step: HousekeepingStep, did: string) => StepWords;
  progress: (step: HousekeepingStep, action: string) => string;
}

/**
 * The agent's stored whiteboard a notes result carries: the State
 * (`{"agentNote": stored}` from notes_agent_set and notes_read,
 * agent/session_tools_notes.go), which is also the value the Notes panel shows.
 */
function storedAgentNote(raw: unknown): string | undefined {
  return isPlainObject(raw) ? str(raw, "agentNote") : undefined;
}

/**
 * The note a notes_agent_set call left, when its row can say: the stored
 * whiteboard its result carried, else the `note` it asked to store. Undefined
 * for a call that failed (it stored nothing) and for a row that carries
 * neither, so a rejected or wrong-typed `note` never reads as a clear.
 */
export function noteLeft(step: Pick<ItemModel, "argumentsJSON" | "error" | "raw">): string | undefined {
  if (step.error !== undefined) return undefined;
  const stored = storedAgentNote(step.raw);
  if (stored !== undefined) return stored;
  return step.argumentsJSON === undefined ? undefined : str(parseArgs(step.argumentsJSON), "note");
}

const CLEARED_NOTE = "cleared its note";

// Whether a notes_agent_set call cleared the note: the note it left is blank.
// A row that can't say (see noteLeft) reads as the tool's usual action, in its
// step, run and running lines alike.
const noteCleared = (step: HousekeepingStep) => {
  const note = noteLeft(step);
  return note !== undefined && nonblank(note) === undefined;
};

// The confirmation a notes_agent_set step's body paints. The routine
// confirmation repeats what a shown note says, so a known note hides it. The
// registry appends its repetition nudge after a blank line when the agent
// makes the same call again (agent/internal/tool/breaker.go's
// appendIntervention); that diagnostic stays painted, since it says something
// the note does not.
function paintedConfirmation(output: string | undefined, noteKnown: boolean): string | undefined {
  if (output === undefined || output === "") return undefined;
  if (!noteKnown) return output;
  const cut = output.indexOf("\n\n");
  if (cut < 0) return undefined;
  return output.slice(cut + 2).trim() || undefined;
}

/**
 * What a notes_agent_set step's body shows: the note the call left, as
 * written, when it has text; the call's intent when it says something the
 * row's line does not; the arguments neither of those consumes; the call's
 * own arguments when the body would otherwise show nothing; and the tool's
 * confirmation only when the body does not already show the note. Both
 * clients read this one decision (the web's NotesAgentSetBody and the phone's
 * step evidence), so the two bodies cannot tell different stories.
 */
export interface AgentNoteBody {
  /** Whether the call's note is known at all; a cleared note is known. */
  known: boolean;
  /** The note the call left, as written, when it has text. */
  note?: string;
  /** The call's intent, when it differs from the row's own line (the call's
   * description); a blank intent, or one the row already states, is
   * consumed and not repeated. */
  intent?: string;
  /** The arguments the note and a string intent do not consume: keys outside
   * the tool's schema and known keys whose values came in the wrong type.
   * Absent when there are none. */
  leftovers?: Record<string, unknown>;
  /** The call's own argument text, painted when the body would otherwise hide
   * it: text that decoded to no fields at all, and a call's arguments when
   * the note is unknown and nothing else is shown (a failed call's `note`,
   * which the failure kept from being the note the call left). */
  rawArguments?: string;
  /** The confirmation to paint; absent when the note itself is shown. */
  output?: string;
}

// What the call says beyond its note: the `intent` when the row's own line
// (its description, blank meaning none) does not already say it (the shared
// intentTextOf), and the arguments a string note and string intent do not
// consume. A wrong-typed note or intent stays unconsumed, so it surfaces as
// evidence rather than vanishing. Reads the call's parsed arguments, which
// the body's other rules share.
function noteArguments(step: Pick<ItemModel, "description">, args: Record<string, unknown>) {
  const noteArg = str(args, "note");
  const intentArg = str(args, "intent");
  const consumed = new Set<string>();
  if (noteArg !== undefined) consumed.add("note");
  if (intentArg !== undefined) consumed.add("intent");
  const leftovers = leftoverArgs(args, consumed);
  const intent = intentTextOf(step, intentArg);
  return {
    ...(intent !== undefined ? { intent } : {}),
    ...(Object.keys(leftovers).length > 0 ? { leftovers } : {}),
  };
}

/** What a notes_agent_set step's body shows, from the step's note, arguments and output. */
export function agentNoteBody(step: HousekeepingStep & Pick<ItemModel, "description">): AgentNoteBody {
  const left = noteLeft(step);
  const known = left !== undefined;
  const note = nonblank(left);
  const args = parseArgs(step.argumentsJSON);
  const parts = noteArguments(step, args);
  const output = paintedConfirmation(step.output, known);
  // Nothing of the call's own says anything: the arguments have to.
  const showsNothing =
    note === undefined && parts.intent === undefined && parts.leftovers === undefined && output === undefined;
  const rawArguments = rawArgumentsText(step.argumentsJSON, args, !known && showsNothing);
  return {
    known,
    note,
    ...parts,
    ...(rawArguments !== undefined ? { rawArguments } : {}),
    output,
  };
}

// A link is named by its label, else its URL.
const linkName = (step: StepArgs) => {
  const args = parseArgs(step.argumentsJSON);
  return str(args, "label")?.trim() || str(args, "url")?.trim() || undefined;
};

// The goal's new status as the tool takes it: complete or blocked.
const goalStatus = (step: StepArgs) => {
  const status = str(parseArgs(step.argumentsJSON), "status");
  return status === "complete" || status === "blocked" ? status : undefined;
};

// The note a compact_context call passed for key, as its schema declares it:
// the string it sent; "" for an absent or null argument, the zero value the
// tool reads; and undefined for anything else, which is a value the registry
// rejected before the tool ran, so the call cleared nothing.
const compactNoteArg = (args: Record<string, unknown>, key: string): string | undefined => {
  const value = args[key];
  return value === undefined || value === null ? "" : str(args, key);
};

// Whether a compact_context call only clears its note, as the tool decides it
// before it prints anything: an empty note, no compaction instructions, and no
// reload_skills selection (absent or null; any other value, an empty array
// included, asks for a compaction). As with noteCleared, a row that cannot say
// (no arguments, a wrong-typed note, or a call that failed) reads as the tool's
// usual action. The tool compares notes with "", not with blank, so a
// whitespace-only note still asks for a compaction.
const onlyClearsNote = (step: HousekeepingStep) => {
  if (step.error !== undefined || step.argumentsJSON === undefined) return false;
  const args = parseArgs(step.argumentsJSON);
  const note = compactNoteArg(args, "note_to_self");
  const instructions = compactNoteArg(args, "compaction_instructions");
  return note === "" && instructions === "" && (args.reload_skills ?? null) === null;
};

// Whether a compact_context call only cleared its note: what the tool
// printed (the start of it: a repeated call gets the registry's repetition
// note after), else, before it has printed, what its arguments ask for. An
// empty note that still asks for a compaction also starts "Note cleared.",
// so the whole first sentence is matched. A step with neither (a
// summary-only row) can't say, and reads as the tool's usual action.
const clearedCompactionNote = (step: HousekeepingStep) => {
  const output = step.output?.trim();
  if (output) return output.startsWith("Note cleared. No compaction requested.");
  return onlyClearsNote(step);
};

const nextPage = (step: StepArgs) => Boolean(str(parseArgs(step.argumentsJSON), "cursor"));

const selectorOf = (step: StepArgs) => str(parseArgs(step.argumentsJSON), "selector")?.trim();

const HOUSEKEEPING: Record<string, HousekeepingTool> = {
  notes_agent_set: {
    action: "updated its note",
    actionFor: (step) => (noteCleared(step) ? CLEARED_NOTE : undefined),
    words: (_step, did) => ({ verb: did }),
    progress: (_step, action) => (action === CLEARED_NOTE ? "Clearing its note" : "Updating its note"),
  },
  notes_read: {
    action: "read the session notes",
    words: (_step, did) => ({ verb: did }),
    progress: () => "Reading the session notes",
  },
  urls_add: {
    action: "added a link",
    words: (step, did) => {
      const name = linkName(step);
      return name ? { verb: "Added link", target: name } : { verb: did };
    },
    progress: (step) => {
      const name = linkName(step);
      return name ? `Adding link ${name}` : "Adding a link";
    },
  },
  urls_remove: {
    action: "removed a link",
    words: (_step, did) => ({ verb: did }),
    progress: () => "Removing a link",
  },
  update_goal: {
    action: "updated the goal",
    words: (step, did) => {
      const status = goalStatus(step);
      const verb = status ? `Marked the goal ${status}` : did;
      if (step.output?.startsWith("No goal is active")) {
        return { verb, detail: "no goal set" };
      }
      const terminalMatch = step.output?.match(/^The goal for this session is already terminal \(([^)]+)\)/);
      if (terminalMatch) {
        return { verb: "Left the goal unchanged", detail: `already ${terminalMatch[1]}` };
      }
      return { verb };
    },
    progress: (step) => {
      const status = goalStatus(step);
      return status ? `Marking the goal ${status}` : "Updating the goal";
    },
  },
  compact_context: {
    action: "asked for a context compaction",
    actionFor: (step) => (clearedCompactionNote(step) ? "cleared its compaction note" : undefined),
    words: (_step, did) => ({ verb: did }),
    progress: (step) => (onlyClearsNote(step) ? "Clearing its compaction note" : "Asking for a context compaction"),
  },
  model_list: {
    action: "listed the available models",
    words: (step, did) => ({ verb: nextPage(step) ? "Listed more models" : did }),
    progress: (step) => (nextPage(step) ? "Listing more models" : "Listing the available models"),
  },
  doctor_evener: {
    action: "checked evener's records",
    words: (step, did) => {
      const selector = selectorOf(step);
      const command = str(parseArgs(step.argumentsJSON), "command")?.trim();
      return {
        verb: did,
        ...(selector ? { target: selector } : {}),
        ...(command ? { detail: command } : {}),
      };
    },
    progress: (step) => {
      const selector = selectorOf(step);
      return selector ? `Checking evener's records ${selector}` : "Checking evener's records";
    },
  },
  communicate: {
    action: "reported to its parent",
    words: (step, did) =>
      parseArgs(step.argumentsJSON).end_turn === true ? { verb: did, detail: "done" } : { verb: did },
    progress: () => "Reporting to its parent",
  },
};

function housekeepingTool(toolName: string | undefined): HousekeepingTool | undefined {
  const name = toolName ?? "";
  return Object.hasOwn(HOUSEKEEPING, name) ? HOUSEKEEPING[name] : undefined;
}

// What this call of tool did, in a run's words.
function actionOf(tool: HousekeepingTool, step: HousekeepingStep | undefined): string {
  return (step && tool.actionFor?.(step)) ?? tool.action;
}

/** What a housekeeping call did, as a run's line says it ("updated its
 * note", or "cleared its note" for a call that cleared it); the tool's usual
 * phrase without a step. Undefined for any other tool. */
export function housekeepingAction(toolName: string, step?: HousekeepingStep): string | undefined {
  const tool = housekeepingTool(toolName);
  return tool ? actionOf(tool, step) : undefined;
}

/** A housekeeping step's words; undefined for any other tool. */
export function housekeepingWords(step: Pick<ItemModel, "toolName"> & HousekeepingStep): StepWords | undefined {
  const tool = housekeepingTool(step.toolName);
  return tool?.words(step, capitalized(actionOf(tool, step)));
}

/** What a running housekeeping step is doing; undefined for any other tool. */
export function housekeepingProgress(step: Pick<ItemModel, "toolName"> & HousekeepingStep): string | undefined {
  const tool = housekeepingTool(step.toolName);
  return tool?.progress(step, actionOf(tool, step));
}

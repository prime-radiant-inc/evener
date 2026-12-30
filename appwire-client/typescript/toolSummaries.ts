// What a tool step says, in both clients: one intent-first line read from the
// step's arguments and output ("Read agent/tree.go · lines 1-40", "Ran go
// test ./agent/..."), and the family a run's summary counts it under. The
// web's tool descriptors call these summaries and the phone's step lines read
// them, so the two never word a step differently.
//
// Every tool no summary covers, an MCP tool among them, still reads as words
// ("Used github: create issue", "Used reindex workspace"), never its raw name.

import { parseAskUserQuestions } from "./askShared";
import { delegateSendTarget, delegateSendWords } from "./delegateSteps";
import { editBatchDiffText, editOperationsOf } from "./editDiff";
import { housekeepingProgress, housekeepingWords } from "./housekeepingSteps";
import { jobListWords, jobProgress, jobStatusWords, jobStopWords } from "./jobSteps";
import { jobWatchWords } from "./jobWatchSteps";
import {
  memoryDeleteWords,
  memoryEditWords,
  memoryProgress,
  memoryReadWords,
  memorySearchWords,
  memoryWriteWords,
} from "./memorySteps";
import type { ItemModel } from "./model";
import { isValidTranscriptRef } from "./steeringNotifications";
import {
  BINARY_PAYLOAD_HEADER,
  composeStepWords,
  diffResultText,
  outlineTargetOf,
  quotedSearchPattern,
  readLineRange,
  type StepWords,
  searchResultCount,
  summaryOf,
  withDetail,
} from "./stepWords";
import { taskMutationSummary } from "./taskListStep";
import { clip, formatByteCount, lineCount, parseArgs, statedIntentOf, str } from "./toolCallText";
import {
  codeCallCounts,
  codeCallEvidence,
  codeCallPhase,
  lastLine,
  outputTails,
  shellOutput,
  webFetchResult,
} from "./toolEvidence";
import {
  findSessionsProgress,
  findSessionsWords,
  readTranscriptProgress,
  readTranscriptWords,
} from "./transcriptSteps";
import { worktreeProgress, worktreeWords } from "./worktreeSteps";

/** What a step's summary reads besides the step: the session's directory,
 * which a shell command's leading `cd <cwd> && ` repeats. */
export interface ToolSummaryContext {
  cwd?: string;
}

/** The parts of a step its summary reads. */
export type ToolStep = Pick<
  ItemModel,
  "toolName" | "argumentsJSON" | "output" | "error" | "raw" | "description" | "outlineMeta"
>;

/** The family a run's summary counts a step under. */
export type ToolFamily =
  | "read"
  | "edit"
  | "search"
  | "fetch"
  | "webSearch"
  | "shell"
  | "code"
  | "skill"
  | "tasks"
  | "transcript"
  | "sessions"
  | "worktree"
  | "ask"
  | "jobs"
  | "memory"
  | "message"
  | "mcp"
  | "tool";

const QUERY_CLIP = 120;

// --- files ------------------------------------------------------------------

/** The file parsed arguments name: file_path, or the older path alias. */
export function filePathOf(args: Record<string, unknown>): string | undefined {
  return str(args, "file_path") ?? str(args, "path");
}

// Tools whose arguments name exactly one file. An outlined row's stripped
// arguments leave the indexed summary target in their place, so the same
// reading of the step survives the strip.
const SINGLE_FILE_TOOL_NAMES = new Set(["edit_file", "read_file", "write_file"]);

/** The file a step read, wrote or edited. */
export function filePathArg(step: Pick<ToolStep, "argumentsJSON" | "outlineMeta" | "toolName">): string | undefined {
  const args = parseArgs(step.argumentsJSON);
  const path = filePathOf(args) ?? editPatchPath(step.toolName, args);
  if (path !== undefined) return path;
  if (step.toolName === undefined || !SINGLE_FILE_TOOL_NAMES.has(step.toolName)) return undefined;
  // The summary target is a path only when the strip removed the arguments:
  // arguments still on the row named no file themselves, so a target beside
  // them is the producer's label rather than a path. A target left beside
  // stripped arguments is trusted because the outline producer writes only an
  // extracted path there, and a stored target from an older build is rebuilt
  // under the current projection before it is served.
  if (step.argumentsJSON) return undefined;
  return step.outlineMeta?.summaryTarget;
}

/** The file a legacy edit_file names inside its v4a patch. */
function editPatchPath(toolName: string | undefined, args: Record<string, unknown>): string | undefined {
  if (toolName !== "edit_file") return undefined;
  return patchTargets(str(args, "patch") ?? "")[0];
}

/** "Read agent/tree.go · lines 1-40", "Read <file>" for an image or a
 * document (base64 data, not lines), or "Read a file" when it names none. */
function readFileWords(step: ToolStep): StepWords {
  const target = filePathArg(step);
  if (!target) return { verb: "Read a file" };
  if (BINARY_PAYLOAD_HEADER.test(step.output ?? "")) return { verb: "Read", target };
  return withDetail({ verb: "Read", target }, readLineRange(parseArgs(step.argumentsJSON), step.output ?? ""));
}

// The pattern a grep looked for, quoted, and where it looked.
function grepTarget(args: Record<string, unknown>): { pattern: string; where: string } | undefined {
  const pattern = str(args, "pattern");
  if (!pattern) return undefined;
  const path = str(args, "path") ?? ".";
  const globFilter = str(args, "glob_filter");
  return {
    pattern: quotedSearchPattern(pattern),
    where: `in ${path}${globFilter ? ` (${globFilter})` : ""}`,
  };
}

/** 'Searched "func settle" in agent (*.go) · 2 hits', or "Searched files". */
function grepWords(step: ToolStep): StepWords {
  const target = grepTarget(parseArgs(step.argumentsJSON));
  if (!target) return { verb: "Searched files" };
  return withDetail(
    { verb: "Searched", target: target.pattern, after: target.where },
    searchResultCount(step.output, "hits"),
  );
}

// The directory a listing named and the pattern it filtered by, if any.
function listTarget(args: Record<string, unknown>): { path: string; pattern?: string } | undefined {
  const path = str(args, "path");
  const pattern = str(args, "pattern");
  if (!path && !pattern) return undefined;
  return { path: path || ".", ...(pattern ? { pattern: `(${pattern})` } : {}) };
}

// list_dir ends its listing with the count it returned: "3 entries" after a
// blank line, the count alone for an empty directory, or "2 of 5 entries
// (offset 0) — more…" (with an optional walk-stop note beneath it) for a page
// of a longer one. A summary says how many it returned; an output without a
// count counts its lines. Only the count header of the trailing footer block
// (agent/internal/filetool/listdir.go's formatDirListing) counts: an entry named
// like a count ("2 entries.md", "2 entries (notes)", "0 entries") in the
// listing body never reads as one.
const LIST_DIR_COUNT_RE =
  /^(\d+)(?:(?: of \d+)? entries \(offset \d+\)(?: — more with [A-Za-z][A-Za-z0-9_-]*\(offset=\d+\))?| entries)$/;

function entries(n: number | string): string {
  return `${n} ${String(n) === "1" ? "entry" : "entries"}`;
}

function footerCountHeader(tail: string): string {
  const trimmed = tail.trimEnd();
  const sep = trimmed.lastIndexOf("\n\n");
  if (sep >= 0) {
    const block = trimmed.slice(sep + 2);
    const nl = block.indexOf("\n");
    return nl >= 0 ? block.slice(0, nl) : block;
  }
  const nl = trimmed.indexOf("\n");
  if (nl >= 0 && trimmed.startsWith("0 ")) {
    const note = trimmed.slice(nl + 1);
    if (note.startsWith("The walk stopped ") || note.startsWith("The listing stopped ")) {
      return trimmed.slice(0, nl);
    }
  }
  return lastLine(trimmed);
}

function listDirCount(output: string | undefined): string | undefined {
  if (!output) return undefined;
  // The footer starts after the listing's trailing blank line (or at index 0
  // when zero entries were returned), with optional note lines beneath its
  // count header and optional registry interventions after a further blank line.
  const tails = outputTails(output);
  for (const tail of tails) {
    const stated = LIST_DIR_COUNT_RE.exec(footerCountHeader(tail))?.[1];
    if (stated !== undefined) return entries(stated);
  }
  // No footer: the listing's own lines, without an intervention after it.
  return entries(lineCount(tails.at(-1) ?? output));
}

/** "Listed agent/internal · 4 entries", or "Listed files". */
function listDirWords(step: ToolStep): StepWords {
  const target = listTarget(parseArgs(step.argumentsJSON));
  if (!target) return { verb: "Listed files" };
  const words: StepWords = { verb: "Listed", target: target.path };
  if (target.pattern) words.after = target.pattern;
  return withDetail(words, listDirCount(step.output));
}

function globPattern(args: Record<string, unknown>): string | undefined {
  return str(args, "pattern") || str(args, "glob") || undefined;
}

/** "Matched agent/**\/*_test.go · 3 matches", or "Searched files". */
function globWords(step: ToolStep): StepWords {
  const pattern = globPattern(parseArgs(step.argumentsJSON));
  if (!pattern) return { verb: "Searched files" };
  return withDetail({ verb: "Matched", target: pattern }, searchResultCount(step.output, "matches"));
}

/** "Edited agent/tree.go · +3 -2", or "Edited a file". */
function editFileWords(step: ToolStep): StepWords {
  const path = filePathArg(step);
  if (!path) return { verb: "Edited a file" };
  const ops = editOperationsOf(parseArgs(step.argumentsJSON));
  if (ops === null) return { verb: "Edited", target: path };
  return { verb: "Edited", target: path, detail: diffResultText(editBatchDiffText(path, ops)) };
}

/** "Wrote agent/tree_order.go", or "Wrote a file". */
function writeFileWords(step: ToolStep): StepWords {
  const path = filePathArg(step);
  return path ? { verb: "Wrote", target: path } : { verb: "Wrote a file" };
}

const PATCH_FILE_HEADER_RE = /^\*\*\* (?:Add|Update|Delete) File: (.+)$/;

// The files a v4a patch touches, in order, each once.
function patchTargets(patch: string): string[] {
  const seen = new Set<string>();
  const targets: string[] = [];
  for (const line of patch.split("\n")) {
    const match = PATCH_FILE_HEADER_RE.exec(line);
    if (match?.[1] !== undefined && !seen.has(match[1])) {
      seen.add(match[1]);
      targets.push(match[1]);
    }
  }
  return targets;
}

/** "Patched agent/tree.go, agent/tree_order.go · +3 -1", or "Patched files". */
function applyPatchWords(step: ToolStep): StepWords {
  const patch = str(parseArgs(step.argumentsJSON), "patch") ?? "";
  const targets = patchTargets(patch);
  if (targets.length === 0) return { verb: "Patched files" };
  return { verb: "Patched", target: targets.join(", "), detail: diffResultText(patch) };
}

// --- shell ------------------------------------------------------------------

/** A shell step's command, from whichever argument the tool names it by. */
export function shellCommand(args: Record<string, unknown>): string {
  return str(args, "command") ?? str(args, "cmd") ?? "";
}

/** The command without a leading `cd <cwd> && ` that only repeats the
 * session's own directory. */
export function stripRedundantCd(command: string, cwd: string | undefined): string {
  if (cwd === undefined || cwd === "") return command;
  const prefix = `cd ${cwd} && `;
  if (!command.startsWith(prefix)) return command;
  const rest = command.slice(prefix.length);
  return rest === "" ? command : rest;
}

function commandOf(step: Pick<ToolStep, "argumentsJSON" | "outlineMeta">, ctx?: ToolSummaryContext): string {
  const command = step.argumentsJSON
    ? shellCommand(parseArgs(step.argumentsJSON))
    : (step.outlineMeta?.summaryTarget ?? "");
  return stripRedundantCd(command, ctx?.cwd).trim();
}

/** "Ran go test ./agent/...", or "Ran a command". The exit code stays out: a
 * failed step says so with its own mark. */
function shellWords(step: ToolStep, ctx?: ToolSummaryContext): StepWords {
  const command = commandOf(step, ctx);
  return command ? { verb: "Ran", target: command } : { verb: "Ran a command" };
}

// --- web ----------------------------------------------------------------------

/** How big a fetched page was: web_fetch's size_bytes (from the one parse,
 * webFetchResult), else its output. */
export function webFetchByteCount(output: string): number {
  return webFetchResult(output)?.bytes ?? output.length;
}

/** "Fetched https://example.com/release-notes · 48213 bytes", or "Fetched a
 * page". */
function webFetchWords(step: ToolStep): StepWords {
  const url = str(parseArgs(step.argumentsJSON), "url");
  if (!url) return { verb: "Fetched a page" };
  const output = step.output ?? "";
  return withDetail({ verb: "Fetched", target: url }, output ? formatByteCount(webFetchByteCount(output)) : undefined);
}

/** The lines of a web search's output that are results. */
export function webSearchResultLines(output: string): string[] {
  return output.split("\n").filter((line) => line.trim() !== "");
}

function searchQuery(args: Record<string, unknown>): string | undefined {
  const query = str(args, "query") || str(args, "q");
  return query ? clip(query, QUERY_CLIP) : undefined;
}

/** 'Searched the web for "go race detector" · 2 results', or "Searched the
 * web". */
function webSearchWords(step: ToolStep): StepWords {
  const query = searchQuery(parseArgs(step.argumentsJSON));
  if (!query) return { verb: "Searched the web" };
  const output = step.output ?? "";
  return withDetail(
    { verb: "Searched the web for", target: `"${query}"` },
    output ? `${webSearchResultLines(output).length} results` : undefined,
  );
}

// --- skills -------------------------------------------------------------------

/** The skill a use_skill step activated. */
export function skillName(step: Pick<ToolStep, "argumentsJSON">): string {
  const args = parseArgs(step.argumentsJSON);
  return str(args, "skill_name") ?? str(args, "name") ?? "";
}

/** The companion doc a use_skill step read, when it names one. */
export function skillDocPath(step: Pick<ToolStep, "argumentsJSON">): string {
  return (str(parseArgs(step.argumentsJSON), "doc") ?? "").trim();
}

/** "Read skill doc: using-code-mode/references/api-reference.md" for a doc
 * read, "Activated skill: systematic-debugging" for an activation, or
 * "Activated a skill" when it names none. */
function useSkillWords(step: ToolStep): StepWords {
  // A durable outline keeps the target where it stripped the short arguments;
  // the companion doc rides summaryDetail so the words keep their distinction.
  const stripped = !step.argumentsJSON;
  const name = skillName(step) || (stripped ? (outlineTargetOf(step) ?? "") : "");
  const doc = skillDocPath(step) || (stripped ? (step.outlineMeta?.summaryDetail ?? "") : "");
  if (doc) return { verb: "Read skill doc:", target: name ? `${name}/${doc}` : doc };
  return name ? { verb: "Activated skill:", target: name } : { verb: "Activated a skill" };
}

// --- tasks ----------------------------------------------------------------------

/** Whether a task_list call asked for a change: a bare call, an empty add and
 * update, or a historical action with nothing in it ("view", an empty
 * "append" or "update", an action this build doesn't know) only reads the
 * list. */
export function taskListChanges(step: Pick<ToolStep, "argumentsJSON">): boolean {
  const args = parseArgs(step.argumentsJSON);
  const nonEmpty = (list: unknown) => Array.isArray(list) && list.length > 0;
  switch (str(args, "action") ?? "") {
    case "":
      return nonEmpty(args.add) || nonEmpty(args.update);
    case "append":
      return nonEmpty(args.tasks);
    case "update":
      return nonEmpty(args.updates);
    default:
      return false;
  }
}

// The latest task the call touched ("☑ Reproduce the race", "→ Fix the
// drain"), as the web's task card folds it; a call that touched no task's
// status says whether it changed the list or only read it.
function taskListWords(step: ToolStep): StepWords {
  const touched = taskMutationSummary(step);
  if (touched) return { verb: touched };
  return { verb: taskListChanges(step) ? "Updated the task list" : "Checked the task list" };
}

// --- questions ------------------------------------------------------------------

// "Asked: [Deploy]", the header of each question the call put, as the web's
// ask_user row says it, or "Asked a question" when none parses. What the user
// answered comes from their reply (askShared's answeredAskUserSuffix), which
// a step alone doesn't carry.
function askUserWords(step: ToolStep): StepWords {
  const questions = parseAskUserQuestions(step);
  if (!questions) return { verb: "Asked a question" };
  return { verb: `Asked: ${questions.map((question) => `[${question.header}]`).join(", ")}` };
}

// --- every other tool ---------------------------------------------------------

/** A tool name's words: its underscores and hyphens are spaces
 * ("create_issue" reads "create issue", "foo-bar" reads "foo bar"). */
export function words(name: string): string {
  return name.replace(/[_-]+/g, " ").trim();
}

/** An MCP tool's server and tool in words. The MCP manager names each tool
 * <server>__<tool>, a hyphen in either turned into an underscore
 * (agent/internal/mcp's sanitizeToolName). The name splits at its first
 * double underscore, so a server whose own name holds one ("my__srv") reads
 * as the part before it; nothing in the name marks the true boundary.
 * Undefined for any other name. */
export function mcpToolParts(toolName: string): { server: string; tool: string } | undefined {
  const at = toolName.indexOf("__");
  if (at <= 0 || at + 2 >= toolName.length) return undefined;
  return { server: words(toolName.slice(0, at)), tool: words(toolName.slice(at + 2)) };
}

/** A tool no summary covers, in words: "Used github: create issue" for an MCP
 * tool, "Used reindex workspace" for any other. Never its raw name. */
export function fallbackToolSummary(step: Pick<ToolStep, "toolName">): string {
  return `Used ${toolInWords(step.toolName ?? "")}`;
}

function toolInWords(name: string): string {
  const mcp = mcpToolParts(name);
  if (mcp) return `${mcp.server}: ${mcp.tool}`;
  return words(name) || "a tool";
}

// --- a running step -------------------------------------------------------------

// What a running step is doing, for the phone's status tray: the summary's
// live form, without the counts its output hasn't given yet.
function progressFor(
  family: ToolFamily,
  step: Pick<ToolStep, "toolName" | "argumentsJSON" | "description" | "raw">,
  ctx?: ToolSummaryContext,
): string {
  const args = parseArgs(step.argumentsJSON);
  const name = step.toolName ?? "";
  switch (family) {
    case "read": {
      const path = filePathArg(step);
      return path ? `Reading ${path}` : "Reading a file";
    }
    case "search": {
      if (name === "glob") {
        const pattern = globPattern(args);
        return pattern ? `Matching ${pattern}` : "Searching files";
      }
      if (name === "list_dir" || name === "list_directory") {
        const target = listTarget(args);
        return target ? `Listing ${target.path}${target.pattern ? ` ${target.pattern}` : ""}` : "Listing files";
      }
      const target = grepTarget(args);
      return target ? `Searching ${target.pattern} ${target.where}` : "Searching files";
    }
    case "edit": {
      if (name === "apply_patch") {
        const targets = patchTargets(str(args, "patch") ?? "");
        return targets.length > 0 ? `Patching ${targets.join(", ")}` : "Patching files";
      }
      const path = filePathArg(step);
      const verb = name === "write_file" ? "Writing" : "Editing";
      return path ? `${verb} ${path}` : `${verb} a file`;
    }
    case "shell": {
      const firstLine = commandOf(step, ctx).split("\n")[0]?.trim();
      return firstLine ? `Running ${firstLine}` : "Running a command";
    }
    case "code": {
      const intent = statedIntentOf(step) ?? runCodeOutline(step).phase;
      return intent ? `Running code: ${intent}` : "Running code";
    }
    case "fetch": {
      const url = str(args, "url");
      return url ? `Fetching ${url}` : "Fetching a page";
    }
    case "webSearch": {
      const query = searchQuery(args);
      return query ? `Searching the web for "${query}"` : "Searching the web";
    }
    case "skill": {
      const skill = skillName(step);
      const doc = skillDocPath(step);
      if (doc) return `Reading skill doc: ${skill ? `${skill}/${doc}` : doc}`;
      return skill ? `Activating skill: ${skill}` : "Activating a skill";
    }
    case "tasks":
      return taskListChanges(step) ? "Updating the task list" : "Checking the task list";
    case "transcript":
      return readTranscriptProgress(step);
    case "sessions":
      return findSessionsProgress(step);
    case "worktree":
      return worktreeProgress(step);
    case "ask":
      return "Asking a question";
    case "jobs":
      return jobProgress(name, step) ?? `Using ${toolInWords(name)}`;
    case "memory":
      return memoryProgress(name, step) ?? `Using ${toolInWords(name)}`;
    case "message": {
      const target = delegateSendTarget(step);
      if (isValidTranscriptRef(target)) return `Sending a message to session ${target}`;
      return target ? `Sending a message to delegate ${target}` : "Sending a message to a delegate";
    }
    case "mcp":
      return `Using ${toolInWords(name)}`;
    case "tool":
      return housekeepingProgress(step) ?? `Using ${toolInWords(name)}`;
  }
}

// --- the table ----------------------------------------------------------------

type WordsOf = (step: ToolStep, ctx?: ToolSummaryContext) => StepWords;

interface ToolEntry {
  family: ToolFamily;
  words: WordsOf;
}

const TOOLS: Record<string, ToolEntry> = {
  read_file: { family: "read", words: readFileWords },
  edit_file: { family: "edit", words: editFileWords },
  write_file: { family: "edit", words: writeFileWords },
  apply_patch: { family: "edit", words: applyPatchWords },
  grep: { family: "search", words: grepWords },
  grep_files: { family: "search", words: grepWords },
  grep_search: { family: "search", words: grepWords },
  glob: { family: "search", words: globWords },
  list_dir: { family: "search", words: listDirWords },
  list_directory: { family: "search", words: listDirWords },
  web_fetch: { family: "fetch", words: webFetchWords },
  web_search: { family: "webSearch", words: webSearchWords },
  shell: { family: "shell", words: shellWords },
  exec_command: { family: "shell", words: shellWords },
  run_shell_command: { family: "shell", words: shellWords },
  run_code: { family: "code", words: runCodeWords },
  use_skill: { family: "skill", words: useSkillWords },
  task_list: { family: "tasks", words: taskListWords },
  read_transcript: { family: "transcript", words: readTranscriptWords },
  read_session_transcript: { family: "transcript", words: readTranscriptWords },
  find_session_transcripts: { family: "sessions", words: findSessionsWords },
  manage_worktree: { family: "worktree", words: worktreeWords },
  ask_user: { family: "ask", words: askUserWords },
  job_status: { family: "jobs", words: jobStatusWords },
  // The retired name for reading a job; old transcripts still carry it.
  job_read_output: { family: "jobs", words: jobStatusWords },
  job_list: { family: "jobs", words: jobListWords },
  job_stop: { family: "jobs", words: jobStopWords },
  job_watch: { family: "jobs", words: jobWatchWords },
  memory_write: { family: "memory", words: memoryWriteWords },
  memory_edit: { family: "memory", words: memoryEditWords },
  memory_read: { family: "memory", words: memoryReadWords },
  memory_search: { family: "memory", words: memorySearchWords },
  memory_delete: { family: "memory", words: memoryDeleteWords },
  delegate: { family: "tool", words: delegateWords },
  delegate_send: { family: "message", words: delegateSendWords },
  // The retired name for sending a delegate a message; old transcripts still
  // carry it.
  job_send_message: { family: "message", words: delegateSendWords },
};

// A delegate call's line is its intent, the model's own words for the
// subagent it starts; the prompt it hands over is far too long for one line.
function delegateWords(step: ToolStep): StepWords {
  return { verb: statedIntentOf(step) ?? fallbackToolSummary(step) };
}

export const delegateSummary = summaryOf(delegateWords);

// A code cell's line is what the model said it was doing (or the phase the
// cell last entered), followed by what its decoded evidence records it did.
// The counts are the same line the phone's evidence and the web's drawer
// show, so the surfaces cannot disagree about a call's shape.
function runCodeWords(step: ToolStep): StepWords {
  const outline = runCodeOutline(step);
  const intent = statedIntentOf(step) ?? outline.phase;
  return withDetail({ verb: intent ? `Ran code: ${intent}` : "Ran code" }, outline.counts);
}

// A run_code step's display facts: the full code-call evidence when the item
// still carries it, otherwise the indexed outline summary a stripped row
// keeps after its raw state is cleared.
function runCodeOutline(step: ToolStep): { counts?: string; phase?: string } {
  const evidence = codeCallEvidence(step);
  if (evidence !== undefined) return { counts: codeCallCounts(evidence), phase: codeCallPhase(evidence) };
  return { counts: step.outlineMeta?.summaryDetail, phase: runCodeOutlinePhase(step) };
}

// Outlines written before run_code indexed a phase carry the generic tool-name
// target; reading it as a phase would say "Ran code: run_code".
function runCodeOutlinePhase(step: ToolStep): string | undefined {
  const target = step.outlineMeta?.summaryTarget;
  return target === step.toolName ? undefined : target;
}

export const readFileSummary = summaryOf(readFileWords);
export const grepSummary = summaryOf(grepWords);
export const listDirSummary = summaryOf(listDirWords);
export const globSummary = summaryOf(globWords);
export const editFileSummary = summaryOf(editFileWords);
export const writeFileSummary = summaryOf(writeFileWords);
export const applyPatchSummary = summaryOf(applyPatchWords);
export const shellSummary = summaryOf(shellWords);
export const webFetchSummary = summaryOf(webFetchWords);
export const webSearchSummary = summaryOf(webSearchWords);
export const useSkillSummary = summaryOf(useSkillWords);
export const askUserSummary = summaryOf(askUserWords);

// Any other job_* tool, one this build has no words for, still counts as a
// job step and says which operation it ran, in words.
const JOB_FALLBACK: ToolEntry = {
  family: "jobs",
  words: (step) => {
    const operation = str(parseArgs(step.argumentsJSON), "operation");
    const verb = `Used ${toolInWords(step.toolName ?? "")}`;
    return { verb: operation ? `${verb}: ${operation}` : verb };
  },
};

function entryFor(toolName: string): ToolEntry | undefined {
  if (Object.hasOwn(TOOLS, toolName)) return TOOLS[toolName];
  return toolName.startsWith("job_") ? JOB_FALLBACK : undefined;
}

/** The family a run's summary counts a step of this tool under. */
export function toolFamily(toolName: string): ToolFamily {
  return entryFor(toolName)?.family ?? (mcpToolParts(toolName) ? "mcp" : "tool");
}

/**
 * The process exit code a tool call records. The typed wire field
 * (ItemModel.exitCode) first; when that is absent — an old daemon that did not
 * populate it — the shell tool's own output footer (shellOutput reads the same
 * "[exit N]" / "exit_code=N" trailer the body shows). Undefined for a non-shell
 * tool or a call that recorded no exit.
 *
 * Both clients read the exit through HERE, so the small inline exit mark cannot
 * appear on one surface and not the other — the divergence isExitOnly's own
 * comment promises cannot happen. The shell family gate is what keeps a stray
 * "[exit 3]" a non-shell tool echoed in its output from being read as an exit.
 */
export function toolExitCode(item: { toolName?: string; output?: string; exitCode?: number }): number | undefined {
  if (item.exitCode !== undefined) return item.exitCode;
  if (toolFamily(item.toolName ?? "") !== "shell") return undefined;
  return shellOutput(item.output ?? "").exitCode;
}

/** A step's words in parts, for any tool: what it did, what it acted on
 * (the target a client can set apart), and what it found. */
export function toolStepWords(step: ToolStep, ctx?: ToolSummaryContext): StepWords {
  const entry = entryFor(step.toolName ?? "");
  if (entry) return entry.words(step, ctx);
  // The session's housekeeping tools are plain tool steps, each worded on its
  // own (housekeepingSteps); any other tool reads by its name.
  return housekeepingWords(step) ?? { verb: fallbackToolSummary(step) };
}

/** A step's one-line summary, for any tool: its words composed. */
export function toolStepSummary(step: ToolStep, ctx?: ToolSummaryContext): string {
  return composeStepWords(toolStepWords(step, ctx));
}

/** What a running step is doing, for any tool: "Reading agent/tree.go",
 * "Running go test ./...", "Using github: create issue". Both clients read a
 * live step through this one form: the phone's tray line and the web
 * descriptor's summary while the item is still in progress. */
export function toolStepProgress(
  step: Pick<ToolStep, "toolName" | "argumentsJSON" | "description" | "raw">,
  ctx?: ToolSummaryContext,
): string {
  return progressFor(toolFamily(step.toolName ?? ""), step, ctx);
}

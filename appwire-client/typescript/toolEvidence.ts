// What a tool step's output says, read from the shapes the tools print, so a
// step's evidence (spec 8.2: "Tapping a step shows its evidence") reads as
// the words and not the envelope: a command's output without its exit
// footer, a fetched page's answer, the skill an activation loaded, and JSON
// pretty-printed (as painted, for the argument blocks both clients show).
// Shared by the web's tool bodies and the phone's step evidence.

import type { ItemModel } from "./model";
import { parseJSONObject, str } from "./toolCallText";
import { isRecord } from "./transcriptValidators";

/** Text pretty-printed when the whole of it is a JSON object or array;
 * undefined for anything else, a bare number or string included. */
export function prettyJSON(text: string): string | undefined {
  try {
    const value: unknown = JSON.parse(text);
    if (typeof value !== "object" || value === null) return undefined;
    return JSON.stringify(value, null, 2);
  } catch {
    return undefined;
  }
}

// The text a body paints for a call's arguments: pretty-printed when the
// whole of it is a JSON object or array, else as the call sent it.
export function paintedJSONText(text: string): string {
  return prettyJSON(text) ?? text;
}

// The shell tool's footer is one bracketed line of " · "-joined segments
// (agent/internal/shelltool/format.go's shelltool.State.Format): the exit code, a
// timeout, a windowed output's pointer, a job still running. Its first
// segment is always one of these. A system reminder may precede it on the
// same line, and the registry may append an intervention after it, set off
// by a blank line (agent/internal/tool/breaker.go's appendIntervention).
const FOOTER_FIRST_SEGMENT_RE =
  /^(?:exit -?\d+|timed out|the foreground wait ended|stopped by evener's runtime limit|no output before the limit|output windowed|output accumulates durably|completion arrives by notification|\d+ bytes dropped|still running as|running in background as)/;
const BRACKETED_RE = /\[([^[\]]*)\]/g;
const TRAILING_REMINDER_RE = /<system-reminder>[\s\S]*?<\/system-reminder>\s*$/;

// The environment that cannot stream ends its output with a bare trailer
// line (runBufferedShell), after an "[ERROR: …]" block when it timed out or
// was cancelled.
const BUFFERED_TRAILER_RE = /^exit_code=(-?\d+) duration_ms=\d+ timed_out=(true|false)$/;

// The buffered environment's own block (runBufferedShell), whole and at the
// end: a cancel, or a timeout with its retry line. An "[ERROR: …]" line the
// command printed is its output.
const ENVIRONMENT_ERROR_RE =
  /\[ERROR: Command (?:was canceled before completion|timed out after \d+ms)\. Partial output is shown above\.(?:\n[^\]]*)?\]\s*$/;

// The body without the block the buffered environment wrote, when it ends in
// one.
function withoutTrailingError(body: string): string {
  return body.replace(ENVIRONMENT_ERROR_RE, "");
}

/** A text's last line. */
export function lastLine(text: string): string {
  return text.slice(text.lastIndexOf("\n") + 1);
}

/** A command's output, read from the tail the shell tool ends it with. */
export interface ShellOutput {
  /** The command's own output, without the footer or anything after it. */
  text: string;
  exitCode?: number;
  /** The command, or its foreground wait, ran out of time. */
  timedOut?: boolean;
  /** The command kept running as a background job. */
  stillRunning?: boolean;
  /** The output was long, so only its start and end are here. */
  windowed?: boolean;
}

/** How far from the end an intervention can start: the registry's are a
 * sentence or two. */
export const OUTPUT_TAIL_WINDOW = 8192;
/** At most this many cuts are tried. */
export const MAX_OUTPUT_TAIL_CUTS = 16;

/** Where the last OUTPUT_TAIL_WINDOW characters of a text begin: the only
 * part a reader searches for how the text ends. */
function tailStart(text: string): number {
  return Math.max(0, text.length - OUTPUT_TAIL_WINDOW);
}

/** Where a tool's own output may end: the whole output, then the output cut
 * at each blank line from the last back, within the output's last
 * OUTPUT_TAIL_WINDOW characters and at most MAX_OUTPUT_TAIL_CUTS of them.
 * The registry appends an intervention after a blank line
 * (agent/internal/tool/breaker.go's appendIntervention), and it may hold
 * blank lines of its own, so a reader takes the first of these that reads
 * as the tool's tail. Bounded, because a running command's output has no
 * footer yet and is read on every render. */
export function outputTails(output: string): string[] {
  const tails = [output];
  const floor = tailStart(output);
  for (
    let cut = output.lastIndexOf("\n\n");
    cut > 0 && cut >= floor && tails.length <= MAX_OUTPUT_TAIL_CUTS;
    cut = output.lastIndexOf("\n\n", cut - 1)
  ) {
    tails.push(output.slice(0, cut));
  }
  return tails;
}

/** A tool's JSON object result, read before any intervention the registry
 * appended after it (a repetition nudge follows a repeated call's result);
 * undefined for output that isn't one. */
export function toolJSONResult(output: string | undefined): Record<string, unknown> | undefined {
  if (!output) return undefined;
  for (const tail of outputTails(output)) {
    const result = parseJSONObject(tail);
    if (result) return result;
  }
  return undefined;
}

function withoutTrailingNewlines(text: string): string {
  return text.replace(/\n+$/, "");
}

function readBracketed(text: string): ShellOutput | undefined {
  // The footer ends the text, so only its last OUTPUT_TAIL_WINDOW characters
  // are searched: a running command's output grows without one.
  const start = tailStart(text);
  const tail = text.slice(start);
  let footer: RegExpMatchArray | undefined;
  for (const match of tail.matchAll(BRACKETED_RE)) {
    const segments = (match[1] ?? "").split(" · ");
    const rest = tail.slice((match.index ?? 0) + match[0].length);
    if (FOOTER_FIRST_SEGMENT_RE.test(segments[0] ?? "") && rest.trim() === "") footer = match;
  }
  if (footer === undefined) return undefined;
  const segments = (footer[1] ?? "").split(" · ");
  const body = text.slice(0, start + (footer.index ?? 0)).replace(TRAILING_REMINDER_RE, "");
  const result: ShellOutput = { text: withoutTrailingNewlines(body) };
  for (const segment of segments) {
    const exit = /^exit (-?\d+)$/.exec(segment);
    if (exit) result.exitCode = Number(exit[1]);
    if (
      /^(?:timed out|the foreground wait ended|stopped by evener's runtime limit|no output before the limit)/.test(
        segment,
      )
    )
      result.timedOut = true;
    if (/^(?:still running as|running in background as)/.test(segment)) result.stillRunning = true;
    if (segment.startsWith("output windowed")) result.windowed = true;
  }
  return result;
}

function readBuffered(text: string): ShellOutput | undefined {
  const trimmed = withoutTrailingNewlines(text);
  const trailer = BUFFERED_TRAILER_RE.exec(lastLine(trimmed));
  if (!trailer) return undefined;
  const cut = trimmed.lastIndexOf("\n");
  const body = cut === -1 ? "" : withoutTrailingError(trimmed.slice(0, cut));
  return {
    text: withoutTrailingNewlines(body),
    exitCode: Number(trailer[1]),
    ...(trailer[2] === "true" ? { timedOut: true } : {}),
  };
}

/** A command's output without the footer the shell tool ends it with (or
 * the buffered environment's trailer), without anything the registry
 * appended after that, and what the footer says. Reads only the tail, so a
 * bracket or an "exit_code=" line the command printed itself stays output. */
export function shellOutput(output: string): ShellOutput {
  const text = output.replace(/\r\n/g, "\n");
  for (const search of outputTails(text)) {
    const read = readBracketed(search) ?? readBuffered(search);
    if (read) return read;
  }
  return { text: withoutTrailingNewlines(text) };
}

// The job a backgrounded shell receipt names, for surfaces that follow the
// job after the tool call returned. The daemon stamps the receipt as one
// segment of the bracketed footer it ends the output with (both wordings —
// "running in background as" for a direct start, "still running as" for a
// promoted wait), appending it after any retention details, and a stale
// daemon could append a byte-count line after the footer. So the id comes
// from the LAST footer-shaped bracket in the tail window, never the first
// match anywhere: a command's own stdout that quotes a receipt loses to the
// daemon's later footer, and a foreground footer after a decoy states no job.
// The id's shape is job_<owner>_<suffix>, so the class must cross the interior
// underscore the owner/suffix boundary writes.
const RECEIPT_JOB_RE = /(?:still running as|running in background as) (job_[A-Za-z0-9_]+)/;
// The daemon's outlineCommandOutputLimit (internal/apptranscript/outline.go):
// an outline row replaces command output larger than this, keeping only a
// bounded shell receipt when it has one. Keep this mirrored with Go.
export const OUTLINE_COMMAND_OUTPUT_LIMIT = 512;

interface BackgroundReceipt {
  receipt: string;
  jobId: string;
}

// The background job receipt in a shell output's last footer-shaped bracket,
// read from one bounded tail slice. FOOTER_FIRST_SEGMENT_RE is anchored at the
// start, so testing the bracket content checks its first segment without
// splitting it.
function findBackgroundReceipt(output: string | undefined): BackgroundReceipt | undefined {
  const text = output ?? "";
  // CRLF -> LF shrinks by at most two to one, so 2x the window still covers
  // the same last OUTPUT_TAIL_WINDOW characters without normalizing a huge
  // output.
  const rawTail = text.slice(Math.max(0, text.length - OUTPUT_TAIL_WINDOW * 2));
  const tail = rawTail.replace(/\r\n/g, "\n").slice(-OUTPUT_TAIL_WINDOW);
  let footer = "";
  for (const match of tail.matchAll(BRACKETED_RE)) {
    const content = match[1] ?? "";
    if (FOOTER_FIRST_SEGMENT_RE.test(content)) footer = content;
  }
  const receipt = RECEIPT_JOB_RE.exec(footer);
  return receipt === null ? undefined : { receipt: receipt[0], jobId: receipt[1] ?? "" };
}

// The bounded background job receipt from a shell output's last footer-shaped
// bracket, if it names a job. A stripped outline row keeps this receipt so its
// collapsed status renderer can still resolve the job while the full body
// hydrates on expansion.
export function backgroundReceiptOf(output: string | undefined): string | undefined {
  const found = findBackgroundReceipt(output);
  if (found === undefined || found.receipt.length + 2 > OUTLINE_COMMAND_OUTPUT_LIMIT) return undefined;
  return `[${found.receipt}]`;
}

export function backgroundJobIdOf(item: ItemModel): string | undefined {
  return findBackgroundReceipt(item.output)?.jobId;
}

/** A fetched page as web_fetch reports it: the model's answer (or, when
 * both models refused, the page's raw content), where it came from, and how
 * big it was. Undefined for an output that isn't web_fetch's JSON. */
export function webFetchResult(output: string): { text?: string; url?: string; bytes?: number } | undefined {
  const record = parseJSONObject(output);
  if (record === undefined) return undefined;
  const text = str(record, "answer") ?? str(record, "content");
  const url = str(record, "url");
  const bytes = typeof record.size_bytes === "number" ? record.size_bytes : undefined;
  // JSON with none of these isn't web_fetch's result.
  if (text === undefined && url === undefined && bytes === undefined) return undefined;
  return {
    ...(text === undefined ? {} : { text }),
    ...(url ? { url } : {}),
    ...(bytes === undefined ? {} : { bytes }),
  };
}

const SKILL_CONTEXT_RE = /^\s*<skill-context>\s*([\s\S]*?)\s*<\/skill-context>\s*$/;
const SKILL_DOC_RE = /^\s*<skill-doc>\s*([\s\S]*?)\s*<\/skill-doc>\s*$/;

/** The skill a use_skill step loaded, from the <skill-context> block an
 * activation returns (its name, description and instructions) or the
 * <skill-doc> block a companion doc read returns (its skill/doc name and
 * content as instructions); markdown either way. Undefined for any other
 * output. */
export function skillContext(
  output: string,
): { name: string; description?: string; instructions: string; notice?: string } | undefined {
  // An intervention the registry appended after a blank line is not the skill.
  for (const search of outputTails(output)) {
    const context = SKILL_CONTEXT_RE.exec(search)?.[1];
    if (context !== undefined) {
      const record = parseJSONObject(context);
      if (record === undefined) return undefined;
      const name = str(record, "name");
      const instructions = str(record, "instructions");
      if (name === undefined || instructions === undefined) return undefined;
      const description = str(record, "description");
      return { name, ...(description ? { description } : {}), instructions };
    }
    const doc = SKILL_DOC_RE.exec(search)?.[1];
    if (doc !== undefined) {
      const record = parseJSONObject(doc);
      if (record === undefined) return undefined;
      const skill = str(record, "skill");
      const docPath = str(record, "doc");
      const content = str(record, "content");
      if (skill === undefined || docPath === undefined || content === undefined) return undefined;
      const name = skill && docPath ? `${skill}/${docPath}` : skill || docPath;
      const notice = str(record, "notice")?.trim();
      return { name, instructions: content, ...(notice ? { notice } : {}) };
    }
  }
  return undefined;
}

// --- a run_code cell's decoded evidence ---------------------------------------

/** One named phase a code cell entered. */
export interface CodeCallPhase {
  phase: string;
}

/** One host tool a code cell called. */
export interface CodeCallToolCall {
  tool: string;
  intent?: string;
  ok: boolean;
  durationMs?: number;
}

/** One sub-LM query a code cell issued. */
export interface CodeCallLLMCall {
  model?: string;
  intent?: string;
  status: string;
  tokens?: number;
  durationMs?: number;
}

/** One delegate a code cell spawned or waited on. */
export interface CodeCallAgentCall {
  delegateId: string;
  agentType?: string;
  intent?: string;
  status: string;
  durationMs?: number;
}

/** A run_code tool item's structured execution provenance, decoded from the
 * code_call key internal/apptranscript attaches to item.raw. */
export interface CodeCallEvidence {
  durationMs?: number;
  phases: CodeCallPhase[];
  toolCalls: CodeCallToolCall[];
  llmCalls: CodeCallLLMCall[];
  agentCalls: CodeCallAgentCall[];
  /** How many nested calls (and phase records) the daemon left out of the
   * retained evidence. Shown as omitted records, never as calls. */
  omittedCalls?: number;
}

function finiteNumber(record: Record<string, unknown>, key: string): number | undefined {
  const value = record[key];
  return typeof value === "number" && Number.isFinite(value) ? value : undefined;
}

function records(value: unknown): Record<string, unknown>[] {
  return Array.isArray(value) ? value.filter(isRecord) : [];
}

// The parsed raw object behind an item, or the object a raw JSON text holds.
// An old item may carry no raw state at all; that is not evidence.
function rawRecord(raw: unknown): Record<string, unknown> | undefined {
  if (isRecord(raw)) return raw;
  return typeof raw === "string" ? parseJSONObject(raw) : undefined;
}

function positive(record: Record<string, unknown>, key: string): number | undefined {
  const value = finiteNumber(record, key);
  return value !== undefined && value > 0 ? value : undefined;
}

function optionalFields(record: Record<string, unknown>) {
  const intent = str(record, "intent");
  const durationMs = positive(record, "duration_ms");
  return { ...(intent ? { intent } : {}), ...(durationMs === undefined ? {} : { durationMs }) };
}

/** A run_code item's decoded code-call evidence from item.raw, or undefined
 * for any item that carries none (an older daemon, a non-code tool, a
 * malformed raw). Never throws. */
export function codeCallEvidence(item: { raw?: unknown } | null | undefined): CodeCallEvidence | undefined {
  const code = rawRecord(item?.raw)?.code_call;
  if (!isRecord(code)) return undefined;
  const phases = records(code.phases).flatMap((record) => {
    const phase = str(record, "phase");
    return phase ? [{ phase }] : [];
  });
  const toolCalls = records(code.tool_calls).flatMap((record) => {
    const tool = str(record, "tool");
    return tool ? [{ tool, ok: record.ok === true, ...optionalFields(record) }] : [];
  });
  const llmCalls = records(code.llm_calls).map((record) => {
    const model = str(record, "actual_route") ?? str(record, "requested_route");
    const tokens = positive(record, "total_tokens");
    return {
      ...(model ? { model } : {}),
      ...optionalFields(record),
      status: str(record, "status") ?? "",
      ...(tokens === undefined ? {} : { tokens }),
    };
  });
  const agentCalls = records(code.agent_calls).map((record) => {
    const agentType = str(record, "agent_type");
    return {
      delegateId: str(record, "delegate_id") ?? "",
      ...(agentType ? { agentType } : {}),
      ...optionalFields(record),
      status: str(record, "status") ?? "",
    };
  });
  const durationMs = positive(code, "duration_ms");
  const omittedCalls = positive(code, "omitted_calls");
  return {
    ...(durationMs === undefined ? {} : { durationMs }),
    phases,
    toolCalls,
    llmCalls,
    agentCalls,
    ...(omittedCalls === undefined ? {} : { omittedCalls }),
  };
}

/** The live raw state a running code cell carries: only a run_code item's own
 * object raw that really holds the code-call envelope, so no other tool's
 * recorded evidence is replaced by live state that means nothing to it. */
export function liveCodeCallRaw(
  item: { toolName?: string; raw?: unknown } | null | undefined,
): Record<string, unknown> | undefined {
  if (item?.toolName !== "run_code") return undefined;
  const raw = item.raw;
  return isRecord(raw) && isRecord(raw.code_call) ? raw : undefined;
}

/** Whether a nested code call reports success. An absent status is unknown,
 * not failed. */
export function codeCallSucceeded(status: string): boolean {
  return status === "" || status === "ok" || status === "completed";
}

function countWords(count: number, singular: string, plural: string, failed: number): string | undefined {
  if (count === 0) return undefined;
  return `${count} ${count === 1 ? singular : plural}${failed > 0 ? ` (${failed} failed)` : ""}`;
}

/** The compact count line both clients and the step summary read: "3 tools
 * (1 failed), 2 sub-LM calls, 1 agent". */
export function codeCallCounts(evidence: CodeCallEvidence | undefined): string | undefined {
  if (evidence === undefined) return undefined;
  const parts = [
    countWords(evidence.toolCalls.length, "tool", "tools", evidence.toolCalls.filter((call) => !call.ok).length),
    countWords(
      evidence.llmCalls.length,
      "sub-LM call",
      "sub-LM calls",
      evidence.llmCalls.filter((call) => !codeCallSucceeded(call.status)).length,
    ),
    countWords(
      evidence.agentCalls.length,
      "agent",
      "agents",
      evidence.agentCalls.filter((call) => !codeCallSucceeded(call.status)).length,
    ),
  ].filter((part) => part !== undefined);
  const omitted = evidence.omittedCalls ?? 0;
  if (omitted > 0) parts.push(`${omitted} ${omitted === 1 ? "record" : "records"} omitted`);
  return parts.length > 0 ? parts.join(", ") : undefined;
}

/** The phase a code cell entered last, its live progress line's fallback when
 * the call states no intent. */
export function codeCallPhase(evidence: CodeCallEvidence | undefined): string | undefined {
  return evidence?.phases.at(-1)?.phase;
}

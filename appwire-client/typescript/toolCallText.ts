// Text and argument helpers for rendering a tool call: truncation, duration and
// byte counts, and the defensive JSON readers and body-field rules a per-tool
// descriptor uses.
// Ground-truth note: the model carries the tool call's own output TEXT
// (item.output), input arguments (item.argumentsJSON), error/denial message
// (item.error), typed shell exit code (item.exitCode), and optional direct
// producer state (item.raw), all mapped by reducer.ts's wireItemToModel. These
// helpers work from text and JSON arguments because their current callers do
// not share a stable structured state shape; a body that has a useful producer
// state parses item.raw at its own domain boundary.
import { formatDurationMs } from "./displayFormat";
import { isPlainObject } from "./plainObject";

// A UTF-16 surrogate pair (U+10000 and up) renders as two code units that mean
// nothing alone. clip keeps a prefix and tailSlice a suffix; each steps its cut
// one unit inward when the kept edge would be half of a pair whose mate fell on
// the dropped side, so the pair is dropped whole and the kept run is one unit
// short of `max`.
function isHighSurrogate(code: number): boolean {
  return code >= 0xd800 && code <= 0xdbff;
}

function isLowSurrogate(code: number): boolean {
  return code >= 0xdc00 && code <= 0xdfff;
}

// clip is a head-truncation: text at or under `max` passes through unchanged;
// over budget, keeps at most the first `max` chars and appends a single
// ellipsis character. A surrogate pair the cut would split is dropped whole,
// so the body can hold `max`-1 units there.
export function clip(text: string, max: number): string {
  if (text.length <= max) return text;
  const cut = isHighSurrogate(text.charCodeAt(max - 1)) ? max - 1 : max;
  return `${text.slice(0, cut)}…`;
}

// The one budget for a tool call's expanded body text (issue #4015). The web's
// shared bodies and the descriptors that clip their own body text read it,
// and the phone clips an agent note at the same budget, so a retune moves
// both surfaces' head clip, tail fold and note together.
export const TOOL_BODY_MAX_CHARS = 8000;

// clipJobID keeps the random suffix visible because jobs from one session
// share their owner prefix.
export function clipJobID(jobID: string): string {
  const max = 26;
  if (jobID.length <= max) return jobID;
  const suffix = jobID.slice(-12);
  const prefixLength = max - suffix.length - 1;
  return `${jobID.slice(0, prefixLength)}…${suffix}`;
}

// tailSlice keeps the LAST `max` chars, advancing the cut one unit when the
// kept run would start on a low surrogate whose high half was cut away
// (dropping the half rather than rendering it alone). Used for shell/read's
// live streaming tail and the tail-fold on success.
export function tailSlice(text: string, max: number): string {
  if (text.length <= max) return text;
  let cut = text.length - max;
  if (isLowSurrogate(text.charCodeAt(cut))) cut += 1;
  return text.slice(cut);
}

// tailFoldNote is the one owner of the tail-elision sentence. tailFold puts it
// above the kept tail slice; a caller that already holds its own rendered tail
// composes it with that tail instead of calling tailFold. The note carries no
// trailing newline, so each caller joins it to exactly one line of content.
export function tailFoldNote(max: number): string {
  return `earlier output not retained — showing the last ${max.toLocaleString("en-US")} chars`;
}

// tailFold no-ops under `max` chars; over budget, prefixes the shared
// elision note before the kept tail. Used wherever a settled (non-error) tool
// output is shown
// so a human always knows text was dropped rather than seeing a
// silently-incomplete transcript.
export function tailFold(text: string, max: number): string {
  if (text.length <= max) return text;
  return `${tailFoldNote(max)}\n${tailSlice(text, max)}`;
}

// formatToolDuration and displayFormat.ts's formatDurationMs are the SAME
// duration rule: a sub-1000ms duration floors at 1ms (rounding, never "0ms");
// 1s-10s shows one decimal with a trailing ".0" stripped; 10s and up rounds to
// whole seconds. This name delegates to the single implementation (formatDurationMs
// rounds to whole ms first) instead of duplicating the rule.
export const formatToolDuration = formatDurationMs;

// formatByteCount never unit-scales (no KB/MB): deliberately literal; singular
// only for exactly 1 byte.
export function formatByteCount(n: number): string {
  return `${n} byte${n === 1 ? "" : "s"}`;
}

// lineCount splits on "\n" and drops exactly one trailing empty element (the
// artifact of a final newline), never more than one. Used for grep/ls/glob's
// hit/entry/match counts.
export function lineCount(text: string): number {
  if (text === "") return 0;
  const lines = text.split("\n");
  if (lines[lines.length - 1] === "") lines.pop();
  return lines.length;
}

// capitalized starts a phrase as a sentence: its first letter upper-cased.
export function capitalized(text: string): string {
  return text.charAt(0).toUpperCase() + text.slice(1);
}

// parseArgs defensively decodes a tool call's argumentsJSON into a plain
// object: undefined input, malformed JSON, or a well-formed-but-non-object
// JSON value (array/string/number/null) all degrade to {} rather than
// throwing - every per-tool descriptor reads optional fields off this with
// `str`/direct indexing, so a blank object is always a safe zero value.
export function parseArgs(argumentsJSON: string | undefined): Record<string, unknown> {
  if (argumentsJSON === undefined) return {};
  try {
    const parsed: unknown = JSON.parse(argumentsJSON);
    return isPlainObject(parsed) ? parsed : {};
  } catch {
    return {};
  }
}

// parseJSONObject is parseArgs' sibling for parsing a tool's own output text
// when that producer's output contract is whole-object JSON (for example
// job_status and delegate). It does not parse item.raw: raw is already the
// producer's direct structured state, and callers that need it validate that
// domain shape explicitly. Returns undefined (not {}) on any failure, so a
// caller can distinguish "no JSON here, fall back to plain text" from
// "valid JSON, happens to be empty".
export function parseJSONObject(text: string | undefined): Record<string, unknown> | undefined {
  if (text === undefined) return undefined;
  try {
    const parsed: unknown = JSON.parse(text);
    return isPlainObject(parsed) ? parsed : undefined;
  } catch {
    return undefined;
  }
}

// trailingBracketFooter extracts the inner text of a trailing "[...]"
// segment - the shape several agent-side formatters end their plain-text
// tool output in (agent/session_tools_shell.go's formatShellResult,
// agent/session_tools_jobs.go's formatJobStop/formatDelegateSend/
// formatJobReadOutput). Returns undefined when the (right-trimmed) text
// doesn't end in a closing bracket at all - a still-running/backgrounded
// call, or a tool with no footer convention.
export function trailingBracketFooter(text: string): string | undefined {
  const trimmed = text.trimEnd();
  if (!trimmed.endsWith("]")) return undefined;
  const openIdx = trimmed.lastIndexOf("[");
  if (openIdx === -1) return undefined;
  return trimmed.slice(openIdx + 1, trimmed.length - 1);
}

/** The one rule for reading a tool call's stated intent (its description):
 * trimmed, and blank means ABSENT. The transcript's tool row, the subagent
 * activity feed and every body's intent decision read this rule, so a
 * whitespace-only description is a line in one surface and nothing in the
 * others. */
export function statedIntentOf(step: { description?: string }): string | undefined {
  const trimmed = step.description?.trim();
  return trimmed === undefined || trimmed === "" ? undefined : trimmed;
}

// The intent a body paints when the row's line does not already say it: the
// call's intent argument unless it is blank or matches the row's own intent.
// Never duplicated, never dropped.
export function intentTextOf(step: { description?: string }, intent: string | undefined): string | undefined {
  const trimmed = intent?.trim();
  if (trimmed === undefined || trimmed === "") return undefined;
  return trimmed === statedIntentOf(step) ? undefined : intent;
}

// Everything a body's pretty blocks did not consume: keys outside the tool's
// schema, and known keys whose values came in the wrong type. A null-prototype
// accumulator (warningFold.ts's prunedForStringify idiom) keeps a key literally
// named __proto__ an own property, so it survives into the block like the
// generic dump shows it. `skip` names an absent-shaped value a tool treats as
// "not provided" (compact_context's null reload_skills).
export function leftoverArgs(
  args: Record<string, unknown>,
  consumed: ReadonlySet<string>,
  skip?: (key: string, value: unknown) => boolean,
): Record<string, unknown> {
  const leftovers: Record<string, unknown> = Object.create(null);
  for (const [key, value] of Object.entries(args)) {
    if (consumed.has(key) || skip?.(key, value)) continue;
    leftovers[key] = value;
  }
  return leftovers;
}

/** The intent argument's disposition beside a body's own pretty blocks: `text`
 * is what the body paints (see intentTextOf), and `leftovers` is what neither
 * the blocks nor the intent consume. A string intent is consumed whether it
 * painted or rode the row's line - a blank one is consumed and painted
 * nowhere - while a wrong-typed intent stays a leftover. `consumed` holds the
 * keys the body's own blocks already took; `skip` is leftoverArgs' escape for
 * an absent-shaped value the tool treats as not provided. */
export function intentDisposition(
  step: { description?: string },
  args: Record<string, unknown>,
  consumed: ReadonlySet<string>,
  skip?: (key: string, value: unknown) => boolean,
): { text: string | undefined; leftovers: Record<string, unknown> } {
  const intent = str(args, "intent");
  const keys = intent === undefined ? consumed : new Set([...consumed, "intent"]);
  return { text: intentTextOf(step, intent), leftovers: leftoverArgs(args, keys, skip) };
}

// nonblank keeps a string that has more than whitespace, else undefined.
export function nonblank(value: string | undefined): string | undefined {
  return typeof value === "string" && value.trim() !== "" ? value : undefined;
}

// A call's untouched argument text, for a body that paints it rather than
// hiding it: text that decoded to no fields at all (malformed JSON, or a
// value that is not an object - parseArgs degrades both to an empty map), or,
// when `paint` is set, any non-blank argument text the body has nothing else
// to show. `args` is the call's arguments as parseArgs read them.
export function rawArgumentsText(
  argumentsJSON: string | undefined,
  args: Record<string, unknown>,
  paint = false,
): string | undefined {
  if (argumentsJSON === undefined || argumentsJSON.trim() === "") return undefined;
  return paint || Object.keys(args).length === 0 ? argumentsJSON : undefined;
}

// str reads a string-typed field off a parsed-args/output object, undefined
// for a missing or non-string value - every descriptor's target/summary
// logic uses this rather than trusting the wire's untyped JSON directly.
export function str(obj: Record<string, unknown>, key: string): string | undefined {
  const value = obj[key];
  return typeof value === "string" ? value : undefined;
}

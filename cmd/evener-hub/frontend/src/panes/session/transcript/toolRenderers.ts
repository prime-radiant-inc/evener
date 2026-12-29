// The tool-renderer registry: one descriptor per tool name (or a job_*-style
// predicate family), keyed off ItemModel.toolName for "commandExecution"
// items. Wave 4 T1 ships the registry + the raw-output fallback; T3
// registers the real per-tool descriptors (read/grep/ls/glob/shell/diff/
// patch/web fetch+search/delegate/job_*/ask_user/sandbox escalation).

import type { ItemModel, ThreadModel } from "@evener/appwire-client";
import { hasItemFailure, parseAnsiLines, parseArgs, prettyJSON, toolStepSummary } from "@evener/appwire-client";
import { type ComponentType, createElement, Fragment } from "react";
import type { ToolIconKind } from "../../../widgets";
import { MCPToolArguments } from "./MCPToolArguments";
import { RawToolOutput } from "./RawToolOutput";

export interface ToolRenderProps {
  item: ItemModel;
  live: boolean;
  // The enclosing session's ref (ToolCallItem's own sessionRef prop,
  // threaded straight through) - undefined for the same reasons ItemRenderProps'
  // own sessionRef is (Session.tsx not yet in the render path, e.g. a future
  // caller that never sets it). The subagent-transcript body is the one
  // consumer today (subagentModule.tsx's openTranscript): a delegate row's
  // "Open transcript" link needs it to record which session to return to
  // (kata 0pzz - a subagent transcript is a child of a specific parent
  // session, and the pane it opens must be able to say so and offer a way
  // back, not just leave the reader to remember it).
  sessionRef?: string;
  /** Snapshot cwd supplied by the owning transcript render context. */
  cwd?: string;
  /** Snapshot served roots supplied by the owning transcript render context. */
  artifactsDir?: string;
  scratchDir?: string;
  /** The transcript view's Find scope: a body whose inner disclosure hides
   * words Find counted opens it on the landing (findReveal's per-view state). */
  disclosureScope?: string;
}

// ToolStatusLineProps carries what a descriptor's statusLine component needs
// beyond the body props: the row's live expanded state (a standalone line
// usually only renders while the body is closed, or when the descriptor's
// expanded surfaces render nothing) and the owning thread model (where the
// stable delegate projection lives).
export interface ToolStatusLineProps extends ToolRenderProps {
  expanded: boolean;
  thread?: ThreadModel;
}

// ToolSummaryContext carries render-path facts a descriptor's summary() may
// need but that ItemModel alone can't answer - the session cwd (shell's
// stripRedundantCd, so a habitual "cd <cwd> && " prefix reads as noise, not
// information) is the one case today. Optional throughout: every descriptor
// but shell's own ignores it.
export interface ToolSummaryContext {
  cwd?: string; // session working directory, when the render path knows it
}

export interface ToolRendererDescriptor {
  match: string | ((toolName: string) => boolean); // exact name or predicate (job_* family)
  // The row's one-line intent-first summary. OPTIONAL: a descriptor that wants
  // exactly the default row words (the package's own step words, toolStepSummary)
  // omits it and inherits DEFAULT_DESCRIPTOR's own rather than copying the lambda
  // and drifting from it. toolRendererFor never returns the omission - see
  // ResolvedToolRendererDescriptor.
  summary?(item: ItemModel, ctx?: ToolSummaryContext): string;
  // The tool-FAMILY glyph riding inline at the start of the row's tool-use
  // line (widgets/toolicon), so the kind of work - shell vs file read vs
  // edit vs web - is scannable down a run of calls without reading the
  // summary text. Optional: a descriptor without one renders no icon, and
  // every unregistered tool - including every MCP tool - inherits the
  // DEFAULT_DESCRIPTOR's generic wrench.
  icon?: ToolIconKind;
  // Fixed-width summary text. The summary face is sans by default (Jesse's
  // review call: fixed-width everywhere made every tool read like a
  // terminal); shell opts in because its summary IS a command.
  monoSummary?: boolean;
  // How this tool behaves when a settled turn's tool calls are folded into a
  // single run row (toolRuns.ts):
  //   "never"         - a card the reader must always see on its own: a
  //                     delegate, an ask, a task list, a skill, a job. It
  //                     breaks the run around it rather than joining one;
  //   "consequential" - a mutating step (an edit, a shell command, a
  //                     worktree change). It folds, and it is what a folded
  //                     run's summary names;
  //   "quiet"         - a read-only step (a read, a search, a web fetch). It
  //                     folds and only ever contributes to the count;
  //   unset           - does not fold. Folding is opt-in per descriptor: an
  //                     unregistered tool (every MCP tool inherits
  //                     DEFAULT_DESCRIPTOR) may have side effects the reader
  //                     must see, so it breaks a run exactly like "never".
  fold?: "never" | "quiet" | "consequential";
  body?: ComponentType<ToolRenderProps>; // expanded content; default raw output
  // foldByDefault opts a body OUT of the verbosity level's expand-details
  // default: it settles folded at EVERY level (activity and full force-expand
  // every other body through the config default), so only the reader's own
  // toggle opens it - and that toggle then persists like any other, through
  // the shared disclosure store. It also outranks the descriptor's own
  // autoExpand nudge: the posture claim wins, so the body settles folded
  // even at the settle moment that would otherwise auto-open it. For a card
  // whose collapsed summary line already carries the news (the task card's
  // window: its folded line names the latest update), so a run of updates
  // reads as quiet one-liners.
  foldByDefault?: boolean;
  // statusLine renders the row's standalone status line, mounted in the slot
  // below the summary/intent on BOTH of the row's render paths. The
  // descriptor owns whether it renders at all: return null while the row's
  // other surfaces carry the status (a delegate's expanded card) - the row
  // only owns where the line sits. The one descriptor with one today is
  // delegate.
  statusLine?: ComponentType<ToolStatusLineProps>;
  // hasBody answers per-item whether the body would render anything.
  // ToolCallItem keys the row's expandability off body presence today, so a
  // descriptor whose body returns null for some items (a summary-only
  // rendering) would offer a disclosure that opens to nothing. Absence keeps
  // today's behavior: any registered body means expandable. The one case
  // today is job_watch, whose clear and terminal catch-up summaries ARE the
  // rendering.
  hasBody?(item: ItemModel): boolean;
  // bodyTexts is the complete text the body holds beyond the error line: a
  // descriptor's body formats the call's fields (and may render the result's
  // producer state) where the generic body showed the arguments. When present
  // it replaces the default output text, so Find searches every retained word,
  // even one the rendering bounds; an empty array marks a body with no
  // searchable text. All of it mounts unless the descriptor names the mounted
  // subset with bodyPreviewTexts, and only a mounted text needs no excerpt.
  bodyTexts?(item: ItemModel): readonly string[];
  // bodyPreviewTexts names the subset of bodyTexts a body mounts while it is
  // open, for a body that bounds a long text and reveals the rest on Find.
  // bodyTexts still carries the whole retained text, so Find searches all of
  // it; a hit outside this subset keeps the excerpt path. Absent means every
  // bodyTexts entry mounts, so an open body needs no excerpt for any of them.
  bodyPreviewTexts?(item: ItemModel): readonly string[];
  // outputImageSize sizes the generic output-images gallery ToolCallItem
  // renders after the body: undefined keeps the default 96px thumbnails,
  // "large" displays each image whole at up to 600px square. The one case
  // today is read_file, whose image reads are the call's output itself (and
  // whose body renders nothing for them - fsTools.tsx).
  outputImageSize?: "large";
  autoExpand?(item: ItemModel): boolean; // e.g. an image read whose picture IS the output
  // failed is a TOOL-SPECIFIC failure signal, OR'd with the generic one
  // ToolCallItem derives from ItemModel.error/status. It exists because a
  // clean tool RESULT can still report a failed action whose failure lives in
  // the shape of its own output, not in error/status. A nonzero exit is NOT
  // such a signal (Jesse, 2026-10-16): it is common and expected, so exit
  // alone is never failure - the row shows the inline exit mark instead (see
  // ToolCallItem's shared toolExitCode read).
  failed?(item: ItemModel): boolean;
  // suppress removes the whole tool-call row from the transcript when true -
  // no summary, no body, nothing (ToolCallItem renders null). Used for a
  // task_list `action:"view"` (a read that legacy renders nothing for) and a
  // malformed non-mutation call: the same "fully suppressed - no card, no
  // divider, no tool-call row" the legacy renderer applied. An errored call is
  // never suppressed here, so its error still surfaces via the generic
  // failed-row treatment in ToolCallItem.
  suppress?(item: ItemModel): boolean;
  // openBesidePath returns the single file path this tool card references (its
  // file arg), or undefined when it references none - the ONLY tools that opt in
  // are the single-file ones (read_file/edit_file/write_file, floor §3.7;
  // multi-target apply_patch and directory/pattern grep/ls/glob are excluded).
  // ToolCallItem turns a non-undefined path into an "open beside" affordance
  // (relativized against the session cwd, out-of-cwd gated - fileOpenBeside.tsx).
  openBesidePath?(item: ItemModel): string | undefined;
  // openBesideInline moves the "open beside" control from the END of the
  // summary to INLINE, right after the target text inside it - the one case
  // today is read_file, whose summary quotes the path verbatim ("Read <path>
  // · lines N-M"), so the control lands between the file name and the line
  // range it opens. Returns the COMPLETE PREFIX of summary()'s own text up
  // to and including the anchor (e.g. "Read " + the path) - ToolRow verifies
  // this with summary.startsWith(...), never searches for it, because a bare
  // substring (the path alone) is ambiguous whenever it also recurs
  // elsewhere in the summary (kata ledger #97: a file bare-named "lines"
  // collides with readLineRange's own literal "lines" meta text). Undefined
  // means no inline anchor; a value that isn't a
  // literal prefix of summary() falls back to the end placement (same
  // "never a dead anchor" contract as summaryLink).
  openBesideInline?(item: ItemModel): string | undefined;
  // openTranscriptRef returns the transcript ref of the child session this
  // tool call targets, or undefined when it targets none - the one case today
  // is delegate_send, whose raw state carries the messaged delegate's
  // transcript_ref. ToolCallItem turns a non-undefined ref into an
  // OpenTranscriptButton in the row's trailing slot (the same control delegate
  // rows use). A data field, not a ReactNode, for the same
  // reason as openBesidePath: the descriptor declares WHAT it targets,
  // ToolCallItem owns the control that opens it.
  openTranscriptRef?(item: ItemModel): string | undefined;
  // openTranscriptIsPeerSession marks when openTranscriptRef names a peer
  // session rather than a delegate child, so ToolCallItem suppresses self and
  // foreign-hub navigation links.
  openTranscriptIsPeerSession?(item: ItemModel): boolean;
  // openTranscriptInline moves the "open transcript" control from the END of
  // the summary to INLINE, right after the target text inside it - the one
  // case today is delegate_send, whose summary names the delegate target
  // before the status meta ("Sent a message to delegate <id> · <status>"), so
  // the control lands between the delegate it opens and the running-state
  // words that describe it. Returns the COMPLETE PREFIX of summary()'s own
  // text up to and including the anchor (e.g. "Sent a message to delegate
  // <id>") - ToolRow verifies this with summary.startsWith(...), never
  // searches for it, following the openBesideInline contract. Undefined means
  // no inline anchor; a value that isn't a literal prefix of summary() falls
  // back to the end placement (the same "never a dead anchor" contract as
  // summaryLink).
  openTranscriptInline?(item: ItemModel): string | undefined;
  // summarySuffix appends extra text to the collapsed row's summary, computed
  // from the FULL thread model rather than just this item - the one case
  // today is ask_user's "— answered: ..." recap (kata h70z), which lives in
  // a LATER, separate userMessage item this item alone can't see. Undefined
  // (every other tool) means no suffix. ToolCallItem re-derives this
  // reactively off a live model subscription, so a settled row's summary
  // updates the moment the answer arrives without item itself needing a new
  // identity.
  summarySuffix?(item: ItemModel, model: ThreadModel | undefined): string | undefined;
  // summaryWhenExpanded replaces the row's summary TEXT while the row is
  // open. A fixed string serves a descriptor whose placeholder never varies
  // (shell: its summary IS the raw one-line command, and the expanded body
  // already renders that same command pretty-printed, so an open row showing
  // the raw line would show the call twice). A function derives the swap text
  // per item, for a descriptor whose open line recaps THAT call (the task
  // card's "Completed "X"; started "Y"" sentence). The summary line itself
  // stays - hiding it (the old shape of this field) lifted the disclosure
  // chevron off the line it rides, onto the intent line or adrift on an
  // intent-less row - so only the text swaps. Undefined (every other tool)
  // renders summary() in both states, as before.
  summaryWhenExpanded?: string | ((item: ItemModel) => string);
  // summaryLink, if present, is a URL that appears verbatim inside this
  // row's own summary() text and should render as a real, clickable link
  // rather than plain text - kata xw3t, the collapsed-row counterpart to
  // tcp9's expanded-body link (web_fetch's "Fetched <url> · N bytes"
  // collapsed-row summary was the one surface tcp9 deliberately left inert;
  // see that field's own kata for why). A parallel field rather than
  // widening summary()'s own return type to ReactNode: summary is ALSO
  // consumed as a plain string by summarySuffix's own concatenation above
  // and ToolRow's collapsed-state truncation (middleSplit) operates on summary
  // as raw characters, not markup - widening the whole contract would touch
  // every one of those for a link only one descriptor has today. Undefined (every
  // descriptor but web_fetch) renders the row exactly as before. When the
  // returned URL is not literally found inside summary(item)'s own text,
  // ToolRow renders the plain text unchanged - never a link pointing
  // somewhere the visible words don't say.
  summaryLink?(item: ItemModel): string | undefined;
}

// The descriptor toolRendererFor hands back: summary() is present (the
// DEFAULT_DESCRIPTOR's own when the registered descriptor omitted it, see
// registerToolRenderer), so consumers (ToolCallItem, toolRuns) read it without
// an optional guard.
export interface ResolvedToolRendererDescriptor extends Omit<ToolRendererDescriptor, "summary"> {
  summary: (item: ItemModel, ctx?: ToolSummaryContext) => string;
}

// A tool call is failed when the shared settled-item predicate says so, or
// when the tool descriptor has a domain-specific failure signal of its own.
// The shared half is the same rule the transcript projector and the native
// app apply, so a call cannot read as failed in one surface and clean in
// another. A nonzero exit is no longer any part of it (Jesse, 2026-10-16): the
// shared predicate dropped it, and no descriptor declares it as a failure
// (shell's exit is the inline mark's source now, not a failed()). So exit
// alone never makes a row fail here - the same as on the phone.
export function toolCallFailed(item: ItemModel): boolean {
  const descriptor = toolRendererFor(item.toolName ?? "");
  return hasItemFailure(item) || (descriptor.failed?.(item) ?? false);
}

// DEFAULT_DESCRIPTOR mirrors legacy renderer-tools.js's own
// toolRenderers.__default__ / defaultRenderer (renderer-tools.js:773-778):
// used for any tool name with no registered descriptor, and the source of the
// summary a descriptor that omits one inherits (registerToolRenderer below).
const DEFAULT_DESCRIPTOR: ResolvedToolRendererDescriptor = {
  match: () => true,
  // A tool no descriptor covers reads in the package's words, as the phone's
  // step lines do: its own where the package has them (a housekeeping tool's
  // "Updated its note"), else the tool in words ("Used github: create issue"),
  // never its raw name.
  summary: toolStepSummary,
  // The generic tool glyph: MCP tools (and any other unregistered name) have
  // no family descriptor, so they all wear the wrench.
  icon: "wrench",
  body: defaultToolBody,
};

const exactRenderers = new Map<string, ResolvedToolRendererDescriptor>();
const predicateRenderers: ResolvedToolRendererDescriptor[] = [];

// The ONE place the default is resolved: a descriptor that omits summary
// inherits DEFAULT_DESCRIPTOR's own here, at registration, so a summary-less
// descriptor is normalized once (at import) and toolRendererFor returns the
// same stored object on every call, with no per-call work. A descriptor that
// carries its own summary is stored unchanged.
export function registerToolRenderer(d: ToolRendererDescriptor): void {
  const renderer = hasSummary(d) ? d : { ...d, summary: DEFAULT_DESCRIPTOR.summary };
  const { match } = renderer;
  if (typeof match === "string") {
    if (!exactRenderers.has(match)) exactRenderers.set(match, renderer);
  } else {
    predicateRenderers.push(renderer);
  }
}

function hasSummary(d: ToolRendererDescriptor): d is ResolvedToolRendererDescriptor {
  return typeof d.summary === "function";
}

export function defaultToolBody(props: ToolRenderProps) {
  return createElement(Fragment, null, createElement(MCPToolArguments, props), createElement(RawToolOutput, props));
}

/** Tool output as a reader sees it: terminal control codes interpreted away,
 * so words split by a colour change still read as one phrase. */
export function outputAsShown(text: string): string {
  if (!text.includes("\u001b")) return text;
  return parseAnsiLines(text)
    .map((line) => line.map((run) => run.text).join(""))
    .join("\n");
}

// The texts the generic body paints: its pretty-printed output (else the raw
// output), and the string values inside the call's arguments however nested -
// field names are plumbing and never collected. Find reads this for an
// unregistered tool, and for a descriptor whose body falls back to the generic
// one, so both paths index the same words.
export function defaultToolBodyTexts(item: ItemModel): readonly string[] {
  const texts: string[] = [];
  const output = item.output ?? "";
  const pretty = prettyJSON(output);
  if (pretty !== undefined) texts.push(pretty);
  else if (output !== "") texts.push(output);
  collectArgStrings(parseArgs(item.argumentsJSON), texts);
  return texts;
}

function collectArgStrings(value: unknown, into: string[]): void {
  if (typeof value === "string") {
    if (value !== "") into.push(JSON.stringify(value).slice(1, -1));
  } else if (Array.isArray(value)) {
    for (const each of value) collectArgStrings(each, into);
  } else if (value !== null && typeof value === "object") {
    for (const each of Object.values(value)) collectArgStrings(each, into);
  }
}

// Exact names (job_stop) outrank family predicates (job_*). Within each
// kind the first registration wins. Only registered names enter the map.
export function toolRendererFor(toolName: string): ResolvedToolRendererDescriptor {
  const exact = exactRenderers.get(toolName);
  if (exact) return exact;
  for (const renderer of predicateRenderers) {
    if (typeof renderer.match === "function" && renderer.match(toolName)) return renderer;
  }
  return DEFAULT_DESCRIPTOR;
}

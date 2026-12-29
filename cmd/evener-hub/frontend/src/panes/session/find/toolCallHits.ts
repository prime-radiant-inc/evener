// What a tool call shows, and where: the texts Find searches for one call, and
// the stretch to show when a body folds its words away.
//
// The invariant (#6336) is that every counted match is one Find can land on
// with its words on screen, so the texts here are only the ones a row paints:
//   - the intent line, on screen at every level;
//   - the summary line, once its own disclosure opens;
//   - the body - error and what a descriptor's body paints (its bodyTexts); a
//     custom body without bodyTexts contributes its output text as before. A
//     landing opens the body; whatever the body's own fold or clip keeps off
//     screen is shown by ToolCallItem's excerpt. A descriptor that bounds a
//     long text can name the mounted subset with bodyPreviewTexts; the full
//     text stays searchable, and a hit outside the preview keeps its excerpt.

import {
  type ItemModel,
  parseAnsiLines,
  type TranscriptDisplayConfigV1,
  type TurnModel,
  textMatchesFind,
} from "@evener/appwire-client";
import { fileCallOutcome } from "../transcript/fileCallOutcome";
import { defaultToolBody, defaultToolBodyTexts, toolRendererFor } from "../transcript/toolRenderers";

// Even with intent off, a call without a separate summary needs its identifying line.
export function hidesToolIntent(summary: string, config?: TranscriptDisplayConfigV1): boolean {
  const content = config?.content;
  return summary.trim() !== "" && content?.kind === "custom" && content.toolCalls && !content.toolIntent;
}

export interface ToolCallTexts {
  /** The row's intent line: always on screen, empty where it shows none. */
  readonly intent: string;
  /** The descriptor's summary line: on screen once its disclosure opens. */
  readonly summary: string;
  /** What only the body holds. Each text is its own string, so a match never
   * spans two. */
  readonly body: readonly string[];
  /** The part of `body` the body mounts once open, when its descriptor bounds
   * a text and reveals the rest on Find. Absent where every body text mounts. */
  readonly visibleBody?: readonly string[];
}

export interface ToolCallContext {
  /** The intent line ToolCallItem paints (displayedIntentOf), read by that
   * renderer's own rule - a delegate's clipped brief included. */
  readonly intent?: string;
  readonly config?: TranscriptDisplayConfigV1;
  readonly turn?: TurnModel;
  /** The session's working directory: a shell summary reads at it. */
  readonly cwd?: string;
}

/** How much of the folded text a landing shows around the match. */
export const FIND_EXCERPT_MAX_CHARS = 400;

/** The summary words the row paints: a delegate row renders none at all
 * (subagentModule owns its presentation) even though its descriptor's own
 * summary() returns text. Both the renderer and Find read this one rule. */
export function displayedSummaryOf(item: ItemModel, summary: string): string {
  return item.toolName === "delegate" ? "" : summary;
}

/** Tool output as a reader sees it: terminal control codes interpreted away,
 * so words split by a colour change still read as one phrase. */
function outputAsShown(text: string): string {
  if (!text.includes("\u001b")) return text;
  return parseAnsiLines(text)
    .map((line) => line.map((run) => run.text).join(""))
    .join("\n");
}

/** The texts one tool call shows, or null where its descriptor suppresses the
 * whole row: nothing it holds could be landed on. */
export function toolCallTexts(item: ItemModel, context: ToolCallContext = {}): ToolCallTexts | null {
  if (item.type !== "commandExecution") return null;
  const descriptor = toolRendererFor(item.toolName ?? "");
  if (descriptor.suppress?.(item)) return null;
  const body: string[] = [];
  const visibleBody: string[] = [];
  const error = item.error ?? "";
  if (error.trim() !== "") body.push(outputAsShown(error));
  const output = item.output ?? "";
  // The generic body (an unregistered or MCP tool) is the one that renders the
  // arguments, and it pretty-prints JSON output; every other descriptor paints
  // its own view of the output (a tail fold, a line clip, a preview).
  if (descriptor.body === defaultToolBody) {
    body.push(...defaultToolBodyTexts(item));
  } else if (descriptor.bodyTexts !== undefined) {
    for (const text of descriptor.bodyTexts(item)) {
      if (text !== "") body.push(text);
    }
    if (descriptor.bodyPreviewTexts !== undefined) {
      for (const text of descriptor.bodyPreviewTexts(item)) {
        if (text !== "") visibleBody.push(text);
      }
    }
  } else if (output !== "") {
    body.push(outputAsShown(output));
  }
  const summary =
    fileCallOutcome(item, context.turn, context.cwd)?.summary ??
    displayedSummaryOf(item, descriptor.summary(item, { cwd: context.cwd }));
  return {
    intent: hidesToolIntent(summary, context.config) ? "" : (context.intent ?? ""),
    summary,
    body,
    ...(descriptor.bodyPreviewTexts === undefined ? {} : { visibleBody }),
  };
}

// The needle is whitespace-collapsed and lowercased (findNeedle); in the text
// its words may be separated by any run of whitespace. Only the excerpt's
// window uses this, never the decision that a text holds the needle.
function pattern(needle: string): RegExp {
  const words = needle.split(" ").map((word) => word.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
  return new RegExp(words.join("\\s+"), "i");
}

/** Whether `text` holds the needle, by the shared rule Find counts with. */
export function holdsNeedle(text: string, needle: string): boolean {
  return textMatchesFind(text, needle);
}

/** At most `budget` characters of `text` around the needle, under a line
 * saying the rest is not shown; the whole text when it fits. Null when the
 * text does not hold the needle. */
export function excerptAround(text: string, needle: string, budget: number): string | null {
  if (!holdsNeedle(text, needle)) return null;
  if (text.length <= budget) return text;
  // Cut from the raw text, so lines keep their shape. The match's offset only
  // chooses the window; the decision above never depends on it, and a text
  // whose words the regex cannot place shows from its top instead.
  const match = pattern(needle).exec(text);
  const start = match === null ? 0 : Math.max(0, Math.min(match.index - budget / 2, text.length - budget));
  const note = `showing ${budget} chars around the match — the rest is not shown`;
  return `${note}\n${text.slice(start, start + budget)}`;
}

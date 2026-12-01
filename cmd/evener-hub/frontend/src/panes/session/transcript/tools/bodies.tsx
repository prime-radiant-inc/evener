// Shared tool-body shapes, reused across several per-tool descriptors
// (fsTools.tsx, shellTool.tsx, editTools.tsx, memoryTools.tsx) rather than
// duplicated per file. Ground truth
// (see protocol/toolCallText.ts's own header): a tool call's ItemModel carries
// output text, input args, error text, and optional direct producer state in
// item.raw.
// These shared bodies intentionally render item.output because read_file can
// return text or an image, grep/list_dir/glob return plain text, and shell's
// structured state is not a common body shape. ToolCallItem surfaces error
// text and failed-row treatment generically; a domain-specific body uses
// item.raw only when its producer state is stable and materially improves the
// display.

import {
  clip,
  type EditOperation,
  editBatchDiffText,
  editOperationsOf,
  filePathOf,
  hasItemFailure,
  type ItemModel,
  isInProgressStatus,
  parseArgs,
  str,
  tailFold,
  tailSlice,
} from "@evener/appwire-client";
import { CodeBlock, DiffBlock } from "../../../../widgets";
import { clipCodePoints } from "../clipCodePoints";
import type { ToolRenderProps } from "../toolRenderers";

interface OutputBodyProps {
  item: { output?: string };
  live: boolean;
}

// The one budget for a tool call's expanded body text (issue #4015). The
// shared bodies here and the descriptors that clip their own body text all
// read it, so a retune moves the head clip, the tail fold and the shell tail
// together.
export const TOOL_BODY_MAX_CHARS = 8000;

// HeadClippedOutputBody mirrors renderer-tools.js's generic cheapToolBody/
// cheapToolBodyDelta/cheapToolBodyEnd shape (grep/ls/glob): a plain head clip
// at TOOL_BODY_MAX_CHARS, no elision note either way - these tools' output is
// small and bounded in the overwhelming case, so head vs. tail doesn't matter
// the way it does for a long-running read/shell stream.
export function HeadClippedOutputBody({ item }: OutputBodyProps) {
  const output = item.output ?? "";
  if (output === "") return null;
  return <CodeBlock text={clip(output, TOOL_BODY_MAX_CHARS)} copyLabel="Copy output" />;
}

// TailFoldedOutputBody mirrors renderer-tools.js's read_file/shell-specific
// bodies: while live, shows the raw last TOOL_BODY_MAX_CHARS chars (so a
// human watching a long stream sees the most recent activity, not a frozen
// head); once settled, folds to the same budget WITH an honest
// elision line. The error text on a failed call is surfaced by ToolCallItem
// above the body (see this file's own header), so this body always renders
// item.output on the tail-fold path regardless of outcome.
export function TailFoldedOutputBody({ item, live }: OutputBodyProps) {
  const output = item.output ?? "";
  if (output === "") return null;
  const text = live ? tailSlice(output, TOOL_BODY_MAX_CHARS) : tailFold(output, TOOL_BODY_MAX_CHARS);
  return <CodeBlock text={text} copyLabel="Copy output" />;
}

export function EditDiffBody({ path, ops }: { path: string; ops: readonly EditOperation[] }) {
  return <DiffBlock unified={editBatchDiffText(path, ops)} />;
}

// EditFileBody synthesizes an edit's diff from its edits[] or legacy
// old_string/new_string input args: the wire carries no diff of its own for edit_file or
// memory_edit, both of which share this shape.
export function EditFileBody({ item }: ToolRenderProps) {
  const args = parseArgs(item.argumentsJSON);
  const ops = editOperationsOf(args);
  if (ops === null) return null;
  return <EditDiffBody path={filePathOf(args) ?? ""} ops={ops} />;
}

// WriteFileBody renders a plain confirmation string ("wrote N bytes to X" —
// or a memory delete's "Removed or already absent: X"); an empty output
// renders nothing.
export function WriteFileBody({ item }: ToolRenderProps) {
  const output = item.output ?? "";
  if (output === "") return null;
  return <div>{output}</div>;
}

/** The literal source a settled, successful write_file paints, clipped at the
 * shared body budget, with the full submitted text kept for Copy. Null where
 * the body shows only its receipt: still live or running, failed, or no
 * content argument. An empty source is a real source with no code block. */
export interface WrittenSource {
  readonly preview: string;
  readonly full: string;
}

export function writtenSource(item: ItemModel, live: boolean): WrittenSource | null {
  if (live || isInProgressStatus(item.status) || hasItemFailure(item)) {
    return null;
  }
  const content = str(parseArgs(item.argumentsJSON), "content");
  if (content === undefined) return null;
  // N code points span at most 2N UTF-16 units, so one unit past that bound
  // already proves overflow; clipping the whole source would walk every code
  // point of a huge write to show only the first N.
  return {
    preview: clipCodePoints(content.slice(0, 2 * TOOL_BODY_MAX_CHARS + 1), TOOL_BODY_MAX_CHARS),
    full: content,
  };
}

// WriteFileSourceBody renders a settled success's literal args.content, never
// disk, with the recorded result beneath it. Missing or unsettled input keeps
// the receipt body; empty source is marked; over-budget source clips visibly.
export function WriteFileSourceBody({ item, live }: ToolRenderProps) {
  const source = writtenSource(item, live);
  if (source === null) return <WriteFileBody item={item} live={live} />;
  return (
    <>
      {source.full === "" ? (
        <div data-empty-source="">Empty file</div>
      ) : (
        <CodeBlock text={source.preview} copyText={source.full} copyLabel="Copy source" fold={false} />
      )}
      <WriteFileBody item={item} live={live} />
    </>
  );
}

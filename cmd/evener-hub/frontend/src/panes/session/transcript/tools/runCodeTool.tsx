// The run_code descriptor: the intent-first step line and the decoded
// CODE_CALLS drawer. The daemon's overlay already appends live nested-call
// lines to a running card, so this body reads only the settled item.raw
// evidence (internal/apptranscript's code_call) and degrades to the source
// and cell output old items still carry.

import {
  type CodeCallEvidence,
  clip,
  codeCallCounts,
  codeCallEvidence,
  codeCallSucceeded,
  formatTokenCount,
  formatToolDuration,
  type ItemModel,
  parseArgs,
  str,
  TOOL_BODY_MAX_CHARS,
  tailFold,
  tailSlice,
  toolStepProgress,
  toolStepSummary,
  words,
} from "@evener/appwire-client";
import { useState } from "react";
import { CodeBlock, Disclosure, ToolIcon, VisuallyHidden } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { useFindReveal } from "../../find/findReveal";
import { holdsNeedle } from "../../find/toolCallHits";
import type { ToolRenderProps } from "../toolRenderers";
import { registerToolRenderer } from "../toolRenderers";
import styles from "./runCodeTool.module.css";
import { ToolMeta } from "./toolMeta";

const CLASS = {
  body: requireClass(styles.body, "runCodeTool.module.css", "body"),
  meta: requireClass(styles.meta, "runCodeTool.module.css", "meta"),
  calls: requireClass(styles.calls, "runCodeTool.module.css", "calls"),
  rows: requireClass(styles.rows, "runCodeTool.module.css", "rows"),
  row: requireClass(styles.row, "runCodeTool.module.css", "row"),
  icon: requireClass(styles.icon, "runCodeTool.module.css", "icon"),
  name: requireClass(styles.name, "runCodeTool.module.css", "name"),
  intent: requireClass(styles.intent, "runCodeTool.module.css", "intent"),
  rowMeta: requireClass(styles.rowMeta, "runCodeTool.module.css", "rowMeta"),
};

// A run of nested activity longer than this folds its tail behind one quiet
// disclosure, so a busy cell stays scannable.
const CALL_PREVIEW = 8;

interface CallRow {
  key: string;
  name: string;
  intent?: string;
  ok: boolean;
  meta?: string;
}

function joinedMeta(...parts: (string | undefined)[]): string | undefined {
  const shown = parts.filter((part) => part !== undefined);
  return shown.length > 0 ? shown.join(" · ") : undefined;
}

// Every nested call the evidence records, in the order it happened by kind:
// host tools first, then sub-LM queries, then delegates.
function callRows(evidence: CodeCallEvidence): CallRow[] {
  const rows: CallRow[] = [];
  evidence.toolCalls.forEach((call, index) => {
    rows.push({
      key: `tool_${index}`,
      name: words(call.tool),
      ...(call.intent ? { intent: call.intent } : {}),
      ok: call.ok,
      ...(call.durationMs === undefined ? {} : { meta: formatToolDuration(call.durationMs) }),
    });
  });
  evidence.llmCalls.forEach((call, index) => {
    const meta = joinedMeta(
      call.tokens === undefined ? undefined : `${formatTokenCount(call.tokens)} tokens`,
      call.durationMs === undefined ? undefined : formatToolDuration(call.durationMs),
    );
    rows.push({
      key: `llm_${index}`,
      name: call.model ?? "Sub-LM call",
      ...(call.intent ? { intent: call.intent } : {}),
      ok: codeCallSucceeded(call.status),
      ...(meta === undefined ? {} : { meta }),
    });
  });
  evidence.agentCalls.forEach((call, index) => {
    rows.push({
      key: `agent_${index}`,
      name: call.agentType ?? (call.delegateId || "Agent"),
      ...(call.intent ? { intent: call.intent } : {}),
      ok: codeCallSucceeded(call.status),
      ...(call.durationMs === undefined ? {} : { meta: formatToolDuration(call.durationMs) }),
    });
  });
  return rows;
}

function codeSource(item: ItemModel): string {
  return str(parseArgs(item.argumentsJSON), "code") ?? "";
}

function sourcePreview(source: string): string {
  return clip(source, TOOL_BODY_MAX_CHARS);
}

// A cell's result is appended after its streamed logs, so the freshest text
// is the tail whether the cell is running or settled; a settled preview folds
// to that tail with the shared earlier-output note.
function outputPreview(output: string, live: boolean): string {
  return live ? tailSlice(output, TOOL_BODY_MAX_CHARS) : tailFold(output, TOOL_BODY_MAX_CHARS);
}

// The searchable texts one nested row paints. bodyTexts and the folded tail's
// Find reveal read the same list so their match sets cannot drift.
function callRowTexts(row: CallRow): string[] {
  return [row.name, ...(row.intent === undefined ? [] : [row.intent]), ...(row.meta === undefined ? [] : [row.meta])];
}

function CallActivityRow({ row }: { row: CallRow }) {
  return (
    <div className={CLASS.row} data-testid="run-code-call" data-status={row.ok ? "ok" : "failed"}>
      <span className={CLASS.icon}>
        <ToolIcon kind={row.ok ? "check" : "cross"} tone={row.ok ? undefined : "danger"} />
      </span>
      <VisuallyHidden>{row.ok ? "Succeeded" : "Failed"}</VisuallyHidden>
      <span className={CLASS.name}>{row.name}</span>
      {row.intent !== undefined && <span className={CLASS.intent}>{row.intent}</span>}
      {row.meta !== undefined && <span className={CLASS.rowMeta}>{row.meta}</span>}
    </div>
  );
}

function CallActivity({ rows, needle }: { rows: readonly CallRow[]; needle: string }) {
  const [showAll, setShowAll] = useState(false);
  const preview = rows.slice(0, CALL_PREVIEW);
  const hidden = rows.slice(CALL_PREVIEW);
  // Find may land on a folded row's words; open the tail so the hit is on
  // screen rather than behind a closed disclosure.
  const hiddenHasFind =
    needle !== "" && hidden.some((row) => callRowTexts(row).some((text) => holdsNeedle(text, needle)));
  const moreOpen = showAll || hiddenHasFind;
  return (
    <div className={CLASS.calls}>
      <div className={CLASS.rows}>
        {preview.map((row) => (
          <CallActivityRow key={row.key} row={row} />
        ))}
      </div>
      {hidden.length > 0 && (
        <Disclosure
          open={moreOpen}
          onOpenChange={setShowAll}
          variant="quiet"
          summary={`${hidden.length} more calls`}
          data-testid="run-code-more"
        >
          <div className={CLASS.rows}>
            {hidden.map((row) => (
              <CallActivityRow key={row.key} row={row} />
            ))}
          </div>
        </Disclosure>
      )}
    </div>
  );
}

function RunCodeBody({ item, live, disclosureScope }: ToolRenderProps) {
  const [showSource, setShowSource] = useState(false);
  const needle = useFindReveal(disclosureScope ?? "", item.id);
  const evidence = codeCallEvidence(item);
  const source = codeSource(item);
  const output = item.output ?? "";
  if (evidence === undefined && source === "" && output === "") return null;
  const sourceText = sourcePreview(source);
  const sourceHasFind = needle !== "" && source !== "" && holdsNeedle(sourceText, needle);
  const sourceOpen = showSource || sourceHasFind;
  const rows = evidence === undefined ? [] : callRows(evidence);
  const counts = evidence === undefined ? undefined : codeCallCounts(evidence);
  const duration = evidence?.durationMs === undefined ? undefined : formatToolDuration(evidence.durationMs);
  const shownOutput = outputPreview(output, live);
  return (
    <div className={CLASS.body}>
      {(counts !== undefined || duration !== undefined) && (
        <div className={CLASS.meta} data-testid="run-code-meta">
          <ToolMeta
            segments={[
              ...(counts === undefined ? [] : [{ key: "counts", content: counts }]),
              ...(duration === undefined ? [] : [{ key: "duration", content: duration }]),
            ]}
          />
        </div>
      )}
      {source !== "" && (
        <Disclosure
          open={sourceOpen}
          onOpenChange={setShowSource}
          variant="quiet"
          summary="JavaScript source"
          data-testid="run-code-source"
        >
          <CodeBlock text={sourceText} copyText={source} language="js" copyLabel="Copy source" fold={false} />
        </Disclosure>
      )}
      {rows.length > 0 && <CallActivity rows={rows} needle={needle} />}
      {output !== "" && (
        <div data-testid="run-code-output">
          <CodeBlock text={shownOutput} copyText={output} copyLabel="Copy output" fold={false} />
        </div>
      )}
    </div>
  );
}

// The counts and duration the body paints, and every nested row's name, intent
// and meta: searchable text both the full and the mounted lists carry.
function evidenceTexts(evidence: CodeCallEvidence | undefined): string[] {
  const texts: string[] = [];
  if (evidence !== undefined) {
    const counts = codeCallCounts(evidence);
    if (counts !== undefined) texts.push(counts);
    if (evidence.durationMs !== undefined) texts.push(formatToolDuration(evidence.durationMs));
    for (const row of callRows(evidence)) texts.push(...callRowTexts(row));
  }
  return texts;
}

// The texts the body retains, for session Find: the whole source and output,
// the counts and duration, and every nested row's name, intent and meta. The
// source and output are bounded only in the render (and in bodyPreviewTexts),
// so a hit beyond a clip still finds the text it would excerpt.
function runCodeBodyTexts(item: ItemModel): readonly string[] {
  const texts: string[] = [];
  const source = codeSource(item);
  if (source !== "") texts.push(source);
  texts.push(...evidenceTexts(codeCallEvidence(item)));
  const output = item.output ?? "";
  if (output !== "") texts.push(output);
  return texts;
}

// The part of those texts the body mounts while open, matching the rendered
// clips exactly so a hit inside a preview never gets a duplicate excerpt.
function runCodeBodyPreviewTexts(item: ItemModel): readonly string[] {
  const texts: string[] = [];
  const source = codeSource(item);
  if (source !== "") texts.push(sourcePreview(source));
  texts.push(...evidenceTexts(codeCallEvidence(item)));
  const output = item.output ?? "";
  // bodyTexts has no live prop; read the wire's own liveness signal, the same
  // one TurnBlock hands the body as `live`.
  if (output !== "") texts.push(outputPreview(output, item.status === "inProgress"));
  return texts;
}

registerToolRenderer({
  match: "run_code",
  icon: "terminal",
  // A code cell can change the workspace; keep its card visible rather than
  // folding it into a run of reads.
  fold: "never",
  summary: (item, ctx) => (item.status === "inProgress" ? toolStepProgress(item, ctx) : toolStepSummary(item, ctx)),
  body: RunCodeBody,
  bodyTexts: runCodeBodyTexts,
  bodyPreviewTexts: runCodeBodyPreviewTexts,
  hasBody(item) {
    // An outlined row's body is still on the hub: the hydrator fetches it when
    // the reader opens the card, so it must stay expandable.
    if (item.bodyOmitted === true) return true;
    return (
      codeCallEvidence(item) !== undefined || str(parseArgs(item.argumentsJSON), "code") !== undefined || !!item.output
    );
  },
});

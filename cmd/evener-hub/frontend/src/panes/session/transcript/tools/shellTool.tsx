// The shell/exec_command/run_shell_command descriptor (parity checklist
// §2's shellRenderer). A nonzero EXIT is not a tool error (Jesse,
// 2026-10-16: "don't call out failed in lists of tool calls just for nonzero
// exits ... show a small x inline on the call"). The wire stamps an honest
// settled status — "failed" only when the tool RESULT carried an error,
// "completed" otherwise (apptranscript.SettledToolStatus,
// appwire_projection.go:438) — and a command that ran and returned nonzero is
// a clean tool result (empty ItemModel.error, status "completed"). So this
// descriptor does NOT declare the exit as a failure; it exposes the exit code
// through the exitCode hook, which ToolCallItem turns into the small inline
// exit mark via the shared isExitOnly rule. The daemon promotes the process
// exit code onto the item as a typed wire field (ItemModel.exitCode), and when
// that is absent (an old daemon that doesn't populate it) the descriptor falls
// back to the output-footer text heuristic: agent/session_tools_shell.go's
// formatShellResult appends a trailing "[exit <N> · ...]" bracketed footer
// whenever the command wasn't backgrounded and an exit code was captured. The
// heuristic looks only inside the FINAL bracketed segment (never the command's
// own stdout/stderr body) to keep false positives unlikely. ItemModel.error
// carries a denial/failure message when the call itself failed or was denied
// (mapped by reducer.ts's wireItemToModel); it drives the generic failed-row
// treatment in ToolCallItem, a distinct signal from a nonzero exit.

import {
  AnsiTailBuffer,
  activityNodeID,
  backgroundJobIdOf,
  parseArgs,
  shellCommand,
  shellOutput,
  shellSummary,
  stripRedundantCd,
  TOOL_BODY_MAX_CHARS,
  tailFoldNote,
} from "@evener/appwire-client";
import { useEffect, useRef, useState } from "react";
import { useThreadsStore } from "../../../../stores/threads";
import {
  useEntityOwnerRef,
  useEntityRoutingRef,
  useEntityViews,
  useJobStatusDemand,
} from "../../../../transcriptDisplay/entityViews";
import { useOptionalTranscriptRenderContext } from "../../../../transcriptDisplay/renderContext";
import { AnsiLineContent, CodeBlock, OpenButton, ShellCommandBlock } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { type JobStatusStripJob, jobStatusStrip } from "../../chrome/activityFormat";
import { useNowTick, useSessionNow } from "../../liveness";
import { fetchLatestJobTail, type LatestJobTail } from "../jobTail";
import { openTranscript } from "../openTranscript";
import type { ToolRenderProps, ToolStatusLineProps } from "../toolRenderers";
import { registerToolRenderer } from "../toolRenderers";

import styles from "./shellTool.module.css";

// shellCommand, stripRedundantCd and the summary: @evener/appwire-client's
// toolSummaries.

// The exit code a command's footer states comes from @evener/appwire-client's
// shellOutput, the one reader of the shell tool's tail (the bracketed
// "[… exit N …]" footer, or the buffered environment's exit_code= trailer),
// which the phone reads too. It reads only the tail, never an "exit_code="
// token a command echoed mid-stream.

// The row summary owns collapsed command presentation. The expanded body owns
// a readable formatted command block and the output block independently.

const CLASS = {
  tailLine: requireClass(styles.tailLine, "shellTool.module.css", "tailLine"),
  statusLine: requireClass(styles.statusLine, "shellTool.module.css", "statusLine"),
};

// Workspace routes can name a different ref from the session that owns
// the activity rows. Only resolve the enclosing route through its context.
function useShellJob(jobId: string | undefined, sessionRef: string | undefined) {
  const entities = useEntityViews();
  const contextOwner = useEntityOwnerRef();
  const route = useEntityRoutingRef();
  const ownerRef = sessionRef === route || !sessionRef ? (contextOwner ?? sessionRef) : sessionRef;
  const view = ownerRef && jobId ? entities?.get(activityNodeID({ kind: "shell", jobId, ownerRef })) : undefined;
  return { job: view?.kind === "job" ? view.row?.job : undefined, ownerRef, contextOwner };
}

// Only an expanded body needs output. Terminal evidence wins if the
// activity list notices settlement before the next tail read does.
function useJobTailRead(
  jobId: string | undefined,
  ownerRef: string | undefined,
  tick: number,
): LatestJobTail | undefined {
  const { job: entityJob, contextOwner } = useShellJob(jobId, ownerRef);
  const resolvedOwner = ownerRef ?? contextOwner;
  const [read, setRead] = useState<LatestJobTail | undefined>(undefined);
  const readJob = read?.job;
  const job = entityJob?.terminal && !readJob?.terminal ? entityJob : (readJob ?? entityJob);
  const live = job?.terminal !== true;
  // biome-ignore lint/correctness/useExhaustiveDependencies: refresh on a live tick or settlement, not every new list or tail object
  useEffect(() => {
    if (jobId === undefined || resolvedOwner === undefined) return;
    // The first read happens whatever the row already knows (a body opened
    // after settlement still shows the final tail); refreshes run while live,
    // plus one last read when activity reports settlement before the read
    // itself did. A read that already states settlement reads nothing more.
    if (read !== undefined && !live && readJob?.terminal === true) return;
    let cancelled = false;
    fetchLatestJobTail(jobId, resolvedOwner).then((result) => {
      // A failed read changes nothing the entity-view row was not already
      // showing, so it never re-renders the surface.
      if (!cancelled && result !== null) setRead(result);
    });
    return () => {
      cancelled = true;
    };
  }, [jobId, resolvedOwner, live, live ? tick : undefined]);
  // The caller sees one resolved projection: the read's own rider when it
  // carried one, else the entity row standing in whole.
  if (read === undefined && job === undefined) return undefined;
  return { tail: read?.tail ?? [], job };
}

// The backgrounded row's expanded body: the full pretty-printed command and
// the job's latest tail — never the baked receipt dump the registry stamped
// into item.output — plus the open-log affordance. The tail is auto-visible
// with the body; the row's own disclosure chevron keeps its default (no
// auto-expand).
function BackgroundedShellBody({
  item,
  sessionRef,
  command,
  rawCommand,
}: {
  item: ToolRenderProps["item"];
  sessionRef?: string;
  command: string;
  rawCommand: string;
}) {
  const jobId = backgroundJobIdOf(item);
  const now = useNowTick(30_000);
  const read = useJobTailRead(jobId, sessionRef, now);
  if (jobId === undefined) return null;
  const tail = read?.tail.length ? read.tail : undefined;
  // The body owns the strip while expanded: one read states both the tail
  // and the outcome, so they never disagree across a settlement.
  return (
    <>
      {command !== "" && <ShellCommandBlock command={command} copyText={rawCommand} />}
      {tail !== undefined && (
        <div>
          {tail.map((line, index) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: parsed tail lines have no durable identity and stay in source order
            <span key={index} className={CLASS.tailLine}>
              <AnsiLineContent line={line} />
            </span>
          ))}
        </div>
      )}
      {read?.job && <BackgroundStatusStrip job={read.job} now={now} />}
      <OpenButton label="Open job log" onClick={() => openTranscript(`job:${jobId}`, sessionRef)} />
    </>
  );
}

// The collapsed strip reads status from the transcript's session jobs list.
function ShellStatusLine({ item, sessionRef, expanded }: ToolStatusLineProps) {
  const jobId = backgroundJobIdOf(item);
  // An expanded row states its strip from the body's own read, so one reader
  // owns both surfaces and no second poll can straddle settlement.
  if (jobId === undefined || expanded) return null;
  return <BackgroundStatusLine jobId={jobId} sessionRef={sessionRef} />;
}

function BackgroundStatusLine({ jobId, sessionRef }: { jobId: string; sessionRef?: string }) {
  const { job: meta, ownerRef, contextOwner } = useShellJob(jobId, sessionRef);
  const demand = meta ? "live" : "missing";
  useJobStatusDemand(jobId, ownerRef !== contextOwner || meta?.terminal ? undefined : demand);
  if (meta === undefined) return null;
  return meta.terminal ? (
    <BackgroundStatusStrip job={meta} now={Date.now()} />
  ) : (
    <RunningBackgroundStatusStrip job={meta} />
  );
}

// A running strip follows the pane clock so its elapsed and quietness keep
// advancing while the jobs sampler is offline (for example while disconnected);
// a settled strip reads only its own endpoints and never subscribes.
function RunningBackgroundStatusStrip({ job }: { job: JobStatusStripJob }) {
  const now = useSessionNow();
  return <BackgroundStatusStrip job={job} now={now} />;
}

function BackgroundStatusStrip({ job, now }: { job: JobStatusStripJob; now: number }) {
  const strip = jobStatusStrip(job, now);
  if (strip === undefined) return null;
  return (
    <span className={CLASS.statusLine} data-shell-status>
      {strip}
    </span>
  );
}

// The dispatcher holds no hooks of its own so the early return cannot change
// a hook order; each branch owns its hooks in its own component.
function ShellBodyContent({ item, live, cwd, sessionRef }: ToolRenderProps) {
  const rawCommand = shellCommand(parseArgs(item.argumentsJSON));
  const command = stripRedundantCd(rawCommand, cwd);
  if (backgroundJobIdOf(item) !== undefined) {
    return <BackgroundedShellBody item={item} sessionRef={sessionRef} command={command} rawCommand={rawCommand} />;
  }
  return (
    <ForegroundShellBody item={item} live={live} sessionRef={sessionRef} command={command} rawCommand={rawCommand} />
  );
}

function ForegroundShellBody({
  item,
  live,
  sessionRef,
  command,
  rawCommand,
}: {
  item: ToolRenderProps["item"];
  live: boolean;
  sessionRef: string | undefined;
  command: string;
  rawCommand: string;
}) {
  const output = item.output ?? "";
  const buffer = useRef<{ itemId: string; sessionRef?: string; live: boolean; tail: AnsiTailBuffer } | undefined>(
    undefined,
  );
  if (
    buffer.current?.itemId !== item.id ||
    buffer.current.sessionRef !== sessionRef ||
    (!live && buffer.current.live)
  ) {
    buffer.current = { itemId: item.id, sessionRef, live, tail: new AnsiTailBuffer(TOOL_BODY_MAX_CHARS) };
  }
  buffer.current.live = live;
  const tail = buffer.current.tail.update(output);
  // The typed exit code's one home is the captured output's trailing footer,
  // but the wire carries the two independently: an output can exist with NO
  // exit trailer of either shape while the typed ItemModel.exitCode is present
  // (a stored transcript predating footer-baking replayed by a newer daemon, a
  // buffered path that lost its line). With the row's hover title retired, the
  // body is the number's only home, so it synthesizes the daemon's own footer
  // shape for exactly that gap - display-only, like the truncated-tail notice
  // below, so Copy output keeps the raw evidence. Two guards keep the
  // synthesis honest: the -1 sentinel of a signalled job (job-control.md:1012
  // - "not a shell code"; formatShellResult omits it from the footer for the
  // same reason) never fabricates an exit line, and an output trailer only
  // suppresses the synthesis when its code AGREES with the typed value, so a
  // trailer that disagrees leaves the authoritative typed footer standing
  // beside the verbatim raw text.
  const exitFooter =
    item.exitCode !== undefined && item.exitCode >= 0 && shellOutput(output).exitCode !== item.exitCode
      ? `[exit ${item.exitCode}]`
      : undefined;
  const renderedOutput =
    tail.renderedText === "" && output === ""
      ? exitFooter
      : exitFooter === undefined
        ? tail.renderedText
        : `${tail.renderedText}\n${exitFooter}`;
  if (command === "" && renderedOutput === undefined) return null;
  return (
    <>
      {command !== "" && <ShellCommandBlock command={command} copyText={rawCommand} />}
      {renderedOutput !== undefined && (
        <CodeBlock
          text={live || !tail.truncated ? renderedOutput : `${tailFoldNote(TOOL_BODY_MAX_CHARS)}\n${renderedOutput}`}
          copyText={tail.copyText}
          copyLabel="Copy output"
          ansi
        />
      )}
    </>
  );
}

function LegacyShellBody(props: ToolRenderProps) {
  const cwd = useThreadsStore((state) =>
    props.sessionRef === undefined ? undefined : state.threads.get(props.sessionRef)?.cwd,
  );
  return <ShellBodyContent {...props} cwd={cwd} />;
}

function ShellBody(props: ToolRenderProps) {
  const context = useOptionalTranscriptRenderContext();
  return context === null ? (
    <LegacyShellBody {...props} />
  ) : (
    <ShellBodyContent {...props} cwd={props.cwd ?? context.thread?.cwd} />
  );
}

registerToolRenderer({
  // These three names are mirrored by the shared toolFamily's shell family
  // (@evener/appwire-client's toolSummaries), which toolExitCode reads the exit
  // code under. The two lists have to agree: a name here and not there is a row
  // whose exit the mark would miss.
  match: (name) => name === "shell" || name === "exec_command" || name === "run_shell_command",
  icon: "terminal",
  monoSummary: true,
  fold: "consequential",
  // The exit code is NOT in the summary: a nonzero exit is announced by the
  // row's small inline mark instead (A2 - "exit 1" as the headline made every
  // failure look like a footnote). The number's home is the real text at the
  // tail of the expanded body: formatShellResult bakes "[exit N]" into the
  // captured output itself (agent/session_tools_shell.go) — and when the
  // output carries no trailer of either shape, the body synthesizes the typed
  // code's line instead (see ShellBodyContent's exitFooter).
  summary: shellSummary,
  body: ShellBody,
  statusLine: ShellStatusLine,
  // The row summary IS the raw one-line command; the expanded body renders
  // that same command pretty-printed. Showing both on an open row duplicated
  // the call, so while expanded the summary text swaps to this placeholder:
  // the summary line stays (it is the line the disclosure chevron rides) and
  // the collapsed row keeps the command, where it is the only glance at it.
  summaryWhenExpanded: "Ran a shell command",
});

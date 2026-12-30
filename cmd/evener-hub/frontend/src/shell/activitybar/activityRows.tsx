// The row grammar of the activity surfaces, on wire data: one agent row, one
// job row, one watch row, shared by the sidebar's tabs. An agent row leads
// with the shared subagent status dot — the working ring stays lit while the
// run is open — while job and watch rows keep glyph tones (alive/attention/
// danger; a settled row stays in the quiet glyph ink); the wording comes from
// the app's own formatters (jobStatusDisplay, watchMeta, watchName) so the
// sidebar can never drift from the rail.

import type { ActivityWatchRow, JobActivityJob, SessionDelegate } from "@evener/appwire-client";
import {
  activityDelegateState,
  activityNodeID,
  delegateWaitText,
  delegateWorkText,
  isFailedDelegateOutcome,
  isFailedJobOutcome,
  jobStatusDisplay,
  statedIntentOf,
  watchMeta,
  watchName,
} from "@evener/appwire-client";
import { ArrowRight, CircleAlert } from "lucide-react";
import type { ReactNode } from "react";
import { ActivityWatchDetail, type ViewingSession } from "../../panes/session/chrome/ActivityWatchDetail";
import {
  authoredIntentOf,
  compactJobHandle,
  firstCommandLine,
  jobStatusDotState,
} from "../../panes/session/chrome/activityFormat";
import { ActivityTime, type ActivityTimeValue, quietFor } from "../../panes/session/chrome/activityTime";
import { Disclosure, ListRow, SubagentDot, ToolIcon, type ToolIconTone } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { WatchGlyph } from "../rail/railIcons";

import styles from "./activitybar.module.css";
import { agentActivityTime, jobActivityTime, watchActivityTime } from "./activityTime";

const CLASS = {
  rowGlyph: requireClass(styles.rowGlyph, "activitybar.module.css", "rowGlyph"),
  rowIntent: requireClass(styles.rowIntent, "activitybar.module.css", "rowIntent"),
  rowIntentMono: requireClass(styles.rowIntentMono, "activitybar.module.css", "rowIntentMono"),
  rowChip: requireClass(styles.rowChip, "activitybar.module.css", "rowChip"),
  watchSummary: requireClass(styles.watchSummary, "activitybar.module.css", "watchSummary"),
  watchGlyph: requireClass(styles.watchGlyph, "activitybar.module.css", "watchGlyph"),
};

function jobTone(job: JobActivityJob): ToolIconTone | undefined {
  if (job.terminal) return undefined;
  switch (jobStatusDotState(job.status, job.terminal)) {
    case "working":
      return "alive";
    case "needs-you":
      return "attention";
    case "failed":
      return "danger";
    default:
      return undefined;
  }
}

function terminalLabel(state: string | undefined) {
  switch (state?.trim().toLowerCase()) {
    case "completed":
      return "Completed";
    case "failed":
      return "Failed";
    case "cancelled":
    case "canceled":
      return "Cancelled";
    default:
      return undefined;
  }
}

// Navigation uses a horizontal arrow. A chevron always folds a branch or detail.
function RowEnd({ value, now, opens }: { value?: ActivityTimeValue; now: number; opens?: boolean }) {
  return (
    <span className={styles.rowEnd}>
      <ActivityTime value={value} now={now} />
      {opens && <ArrowRight size={14} aria-hidden="true" />}
    </span>
  );
}

function agentStateText(sub: SessionDelegate): string {
  return activityDelegateState({ ...sub, branch: {} }).status;
}

function agentIsSuccessful(sub: SessionDelegate): boolean {
  if (!sub.terminal) return false;
  const outcome = sub.outcome?.trim().toLowerCase();
  if (outcome) return ["completed", "done", "success"].includes(outcome);
  return agentStateText(sub) === "completed";
}

function RowStatus({ wireStatus }: { wireStatus: string }) {
  return <span aria-hidden="true" data-activity-status data-status={wireStatus} hidden />;
}

export function delegateRowName(sub: SessionDelegate): string {
  return sub.name?.trim() || statedIntentOf(sub) || sub.task || sub.delegateId;
}

export function AgentRow({
  sub,
  onDrill,
  now,
  omitSubagentWait = false,
  trailingAction,
  anchorId,
  treeDepth,
  treeParent,
  current,
  currentInside,
}: {
  sub: SessionDelegate;
  onDrill?: () => void;
  now: number;
  omitSubagentWait?: boolean;
  trailingAction?: ReactNode;
  anchorId?: string;
  treeDepth?: number;
  treeParent?: string;
  current?: boolean;
  currentInside?: string;
}) {
  const successful = agentIsSuccessful(sub);
  const failed = sub.terminal ? isFailedDelegateOutcome(sub.outcome) : false;
  const status = agentStateText(sub);
  // A row held open by the delegate's own running job says so instead of the
  // bare running word, on the visible meta and in the accessible description.
  const wait = delegateWaitText(sub);
  const work = delegateWorkText(sub, status, omitSubagentWait ? { omitSubagents: true } : undefined);
  const name = delegateRowName(sub);
  const commonProps = {
    variant: "plain" as const,
    "aria-description":
      treeDepth === undefined
        ? wait || status
        : [`Level ${treeDepth + 1}`, treeParent && `under ${treeParent}`, wait || status].filter(Boolean).join(", "),
    leading: (
      <span className={CLASS.rowGlyph}>
        <SubagentDot delegate={sub} now={now} labeled />
      </span>
    ),
    label: (
      <span data-agent-name="" title={`${name} · ${status}`}>
        <RowStatus wireStatus={sub.status} />
        {name}
      </span>
    ),
    "aria-current": current || undefined,
    "data-agent-depth": treeDepth,
    value: (
      <RowEnd
        value={treeDepth !== undefined && !sub.terminal ? undefined : agentActivityTime(sub)}
        now={now}
        opens={Boolean(onDrill)}
      />
    ),
    // The intent replaces the status word here; the label's title keeps the
    // word reachable, JobRow's pattern for a value the meta line hides.
    meta: currentInside ? (
      <span title={work} data-activity-meta data-current-inside="">
        Current agent · {currentInside}
      </span>
    ) : successful || work === "" ? undefined : (
      <span title={work} data-activity-meta data-failed={failed || undefined}>
        {work}
      </span>
    ),
    "data-activity-anchor": anchorId ?? activityNodeID({ ...sub, kind: "delegate" }),
  };
  return onDrill ? (
    <ListRow {...commonProps} onSelect={onDrill} trailingAction={trailingAction} />
  ) : (
    <ListRow {...commonProps} />
  );
}

// The Jobs tab's row: the intent names the work, the strip states what the
// job is doing now (status word, elapsed, quietness). The label clamps to two
// lines; the raw command and the entity id link stay out of the row — the
// log pane owns the command, the tooltip owns the full id. A description that
// merely repeats the command is not authored intent, so the row falls to the
// command's first line instead of restating the whole command as the label.
export function JobRow({ job, onOpen, now }: { job: JobActivityJob; onOpen?: () => void; now: number }) {
  const intent = authoredIntentOf(job);
  const label = intent || firstCommandLine(job.command) || compactJobHandle(job.jobId);
  const display = jobStatusDisplay(job.status, job.reason);
  const status = terminalLabel(display) ?? display;
  const failed = job.terminal && isFailedJobOutcome(job.outcome);
  const quiet = job.terminal ? undefined : quietFor(job.lastOutputAt, now);
  return (
    <ListRow
      variant="plain"
      aria-description={display}
      leading={
        <span className={CLASS.rowGlyph}>
          <ToolIcon kind="job" tone={jobTone(job)} />
        </span>
      }
      label={
        <span className={intent ? CLASS.rowIntent : CLASS.rowIntentMono} title={job.jobId}>
          <RowStatus wireStatus={job.status} />
          {label}
        </span>
      }
      value={<RowEnd value={jobActivityTime(job)} now={now} opens={Boolean(onOpen)} />}
      meta={
        <>
          <span className={CLASS.rowChip} data-activity-word>
            {failed && <CircleAlert className={styles.failure} size={13} aria-hidden="true" />}
            {status}
          </span>
          {quiet === undefined ? null : (
            <span className={CLASS.rowChip} data-activity-quiet>
              {quiet}
            </span>
          )}
        </>
      }
      onSelect={onOpen}
      data-activity-anchor={activityNodeID({ ...job, kind: "shell" })}
    />
  );
}

export function WatchRow({ row, now, viewing }: { row: ActivityWatchRow; now: number; viewing?: ViewingSession }) {
  const { watch } = row;
  const outcome = watch.state === "ended" ? terminalLabel(watch.watch.endReason) : undefined;
  const detail = watchMeta(watch, now, outcome);
  return (
    <div data-activity-anchor={row.id}>
      <Disclosure
        id={`sidebar-${row.id}`}
        summaryClassName={CLASS.watchSummary}
        summary={
          <ListRow
            variant="plain"
            data-watch-row=""
            leading={<WatchGlyph className={CLASS.watchGlyph} testId={`sidebar-watch-${watch.watch.id}`} />}
            label={
              <span data-watch-name="" title={watchName(watch)}>
                {watchName(watch)}
              </span>
            }
            value={<RowEnd value={watchActivityTime(watch)} now={now} />}
            meta={
              outcome === "Failed" ? (
                <span title={detail}>
                  <CircleAlert className={styles.failure} size={13} aria-hidden="true" />
                  {detail}
                </span>
              ) : (
                detail
              )
            }
          />
        }
      >
        <ActivityWatchDetail underSummary row={row} now={now} viewing={viewing} />
      </Disclosure>
    </div>
  );
}

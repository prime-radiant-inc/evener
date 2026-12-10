import { friendlyErrorMessage, parseTimestampMs } from "@evener/appwire-client";
import { useState } from "react";
import { usePaneDocument } from "../../shell/paneDocument";
import type { PaneProps } from "../../shell/paneRegistry";
import { useVisibleInterval } from "../../shell/useVisibleInterval";
import {
  Button,
  CodeBlock,
  CopyButton,
  EmptyState,
  InlineNotice,
  PaneScaffold,
  Skeleton,
  useToasts,
} from "../../widgets";
import type { SchedulesPaneParams } from "./index";
import { JobRow } from "./JobRow";
import styles from "./schedulesPane.module.css";
import { useSchedules } from "./useSchedules";

const NOW_TICK_MS = 30_000;
const ACTIVE_RUN_POLL_MS = 5_000;

const EXAMPLE_SCHEDULE_TOML = [
  'name = "Morning review"',
  'cron = "30 8 * * MON-FRI"',
  'timezone = "America/Los_Angeles"',
  'session = "sticky"',
  'cwd = "/path/to/repo"',
  'model = "anthropic/claude-sonnet-4-5"',
  'prompt = "Review pull requests opened since the last run."',
].join("\n");

const ORPHAN_ACTIVE_RUN_RE = /^schedule (\S+) has an uncancelled \S+ run while its definition is absent or invalid$/;

function keyedWarnings(warnings: readonly string[]): Array<{ key: string; text: string; orphanJobId: string | null }> {
  const counts = new Map<string, number>();
  return warnings.map((text) => {
    const next = (counts.get(text) ?? 0) + 1;
    counts.set(text, next);
    const match = ORPHAN_ACTIVE_RUN_RE.exec(text);
    return { key: next === 1 ? text : `${text}#${next}`, text, orphanJobId: match?.[1] ?? null };
  });
}

export default function SchedulesPane({ paneId, focused }: PaneProps<SchedulesPaneParams>) {
  const { state, refreshing, isReady, refresh, runs, runNow, setEnabled, deleteJob } = useSchedules();
  const toasts = useToasts();
  const [now, setNow] = useState(() => Date.now());
  const [retryingOrphanId, setRetryingOrphanId] = useState<string | null>(null);
  const ownerDocument = usePaneDocument();
  useVisibleInterval(() => setNow(Date.now()), NOW_TICK_MS, state.jobs.length > 0, ownerDocument);
  const hasActiveRun = state.jobs.some((job) => job.activeRun !== undefined);
  const hasDueOccurrence = state.jobs.some((job) => {
    if (!job.enabled || job.pausedBy) return false;
    const nextMs = parseTimestampMs(job.nextOccurrences?.[0]);
    return nextMs !== undefined && nextMs <= now;
  });
  const shouldPoll = state.status === "ready" && !refreshing && (hasActiveRun || hasDueOccurrence);
  useVisibleInterval(refresh, ACTIVE_RUN_POLL_MS, shouldPoll, ownerDocument);

  const warnings = keyedWarnings(state.warnings);
  const activeJobIds = new Set(state.jobs.map((job) => job.id));

  async function handleRetryOrphanCancel(jobId: string) {
    if (retryingOrphanId !== null) return;
    setRetryingOrphanId(jobId);
    try {
      await deleteJob(jobId);
    } catch (err: unknown) {
      toasts.push("error", friendlyErrorMessage(err), "schedule-delete-error");
    } finally {
      setRetryingOrphanId(null);
    }
  }

  return (
    <PaneScaffold title="Schedules" paneId={paneId} focused={focused}>
      <div className={styles.content}>
        <div className={styles.paneActions} data-testid="schedules-actions">
          <Button variant="quiet" size="sm" onClick={refresh} disabled={state.status === "loading" || refreshing}>
            Refresh
          </Button>
        </div>

        {state.status === "ready" && warnings.length > 0 && (
          <InlineNotice tone="danger" title="Schedule warnings">
            <div className={styles.warningList}>
              {warnings.map((warning) => (
                <div key={warning.key} className={styles.warningRow}>
                  <p className={styles.warningItem}>{warning.text}</p>
                  {warning.orphanJobId && !activeJobIds.has(warning.orphanJobId) && (
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={retryingOrphanId !== null}
                      onClick={() => void handleRetryOrphanCancel(warning.orphanJobId as string)}
                    >
                      Retry cancel
                    </Button>
                  )}
                </div>
              ))}
            </div>
          </InlineNotice>
        )}

        {state.status === "loading" && state.jobs.length === 0 && (
          <div className={styles.loadingBox}>
            <Skeleton lines={3} />
          </div>
        )}

        {state.status === "error" && (
          <InlineNotice
            tone="danger"
            title="Could not load schedules"
            action={
              <Button variant="secondary" size="sm" onClick={refresh}>
                Retry
              </Button>
            }
          >
            {state.error ?? "The hub did not return the schedules list."}
          </InlineNotice>
        )}

        {state.status === "ready" && state.jobs.length === 0 && (
          <div className={styles.blankState}>
            <EmptyState
              title="No scheduled jobs"
              hint={
                state.schedulesDir
                  ? `Add a .toml file in ${state.schedulesDir} or ask a Manager session to create a schedule.`
                  : "Add a .toml file in the hub schedules directory or ask a Manager session to create a schedule."
              }
              reason="empty"
              action={
                state.schedulesDir ? (
                  <CopyButton
                    text={state.schedulesDir}
                    label="Copy directory path"
                    presentation="text"
                    variant="secondary"
                    size="sm"
                  />
                ) : undefined
              }
            />
            <div className={styles.exampleBlock}>
              <CodeBlock text={EXAMPLE_SCHEDULE_TOML} language="toml" copyLabel="Copy example TOML" fold={false} />
            </div>
          </div>
        )}

        {state.jobs.length > 0 && (
          <ul className={styles.list} aria-label="Scheduled jobs">
            {state.jobs.map((job) => (
              <JobRow
                key={job.id}
                job={job}
                now={now}
                isReady={isReady}
                onLoadRuns={runs}
                onRunNow={runNow}
                onSetEnabled={setEnabled}
                onDelete={deleteJob}
              />
            ))}
          </ul>
        )}
      </div>
    </PaneScaffold>
  );
}

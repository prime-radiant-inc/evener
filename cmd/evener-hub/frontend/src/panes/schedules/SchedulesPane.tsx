import type { ScheduleJobView } from "@evener/appwire-client";
import { useState } from "react";
import { usePaneDocument } from "../../shell/paneDocument";
import type { PaneProps } from "../../shell/paneRegistry";
import { useVisibleInterval } from "../../shell/useVisibleInterval";
import {
  Badge,
  Button,
  Chip,
  type ChipTone,
  CodeBlock,
  CopyButton,
  EmptyState,
  formatAbsoluteTime,
  InlineNotice,
  ListRow,
  PaneScaffold,
  Skeleton,
  Switch,
  Timestamp,
} from "../../widgets";
import type { SchedulesPaneParams } from "./index";
import styles from "./schedulesPane.module.css";
import { useSchedules } from "./useSchedules";

const NOW_TICK_MS = 30_000;

const EXAMPLE_SCHEDULE_TOML = [
  'name = "Morning review"',
  'cron = "30 8 * * MON-FRI"',
  'timezone = "America/Los_Angeles"',
  'session = "sticky"',
  'cwd = "/path/to/repo"',
  'model = "anthropic/claude-sonnet-4-5"',
  'prompt = "Review pull requests opened since the last run."',
].join("\n");

const NOOP_TOGGLE = () => {};

function targetModeFor(session: string): { label: string; isExplicitRef: boolean } {
  const trimmed = session.trim();
  if (trimmed === "" || trimmed === "sticky") return { label: "sticky", isExplicitRef: false };
  if (trimmed === "fresh") return { label: "fresh", isExplicitRef: false };
  return { label: trimmed, isExplicitRef: true };
}

function activeRunTone(status: string): ChipTone {
  if (status === "running") return "alive";
  if (status === "pending" || status === "claimed") return "attention";
  return "neutral";
}

function lastRunTone(status: string): ChipTone {
  if (status === "succeeded") return "alive";
  if (status === "failed" || status === "interrupted") return "danger";
  return "neutral";
}

function parseIsoMs(iso: string | undefined): number | null {
  if (!iso) return null;
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? null : ms;
}

function keyedWarnings(warnings: readonly string[]): Array<{ key: string; text: string }> {
  const counts = new Map<string, number>();
  return warnings.map((text) => {
    const next = (counts.get(text) ?? 0) + 1;
    counts.set(text, next);
    return { key: next === 1 ? text : `${text}#${next}`, text };
  });
}

function ScheduleJobListItem({ job, now }: { job: ScheduleJobView; now: number }) {
  const displayName = job.name || job.id;
  const target = targetModeFor(job.session);
  const nextIso = job.nextOccurrences?.[0];
  const nextMs = parseIsoMs(nextIso);
  const lastRunEndedMs = parseIsoMs(job.lastRun?.endedAt);
  const failStreak = job.failStreak ?? 0;

  const hasChips = job.activeRun !== undefined || job.lastRun !== undefined || failStreak > 0 || Boolean(job.pausedBy);

  return (
    <li className={styles.rowItem} aria-label={displayName}>
      <ListRow
        variant="plain"
        label={<span className={styles.jobName}>{displayName}</span>}
        chips={
          hasChips ? (
            <>
              {job.activeRun !== undefined && (
                <Chip tone={activeRunTone(job.activeRun.status)} kind="active-run">
                  {job.activeRun.status}
                </Chip>
              )}
              {job.lastRun !== undefined && (
                <Chip tone={lastRunTone(job.lastRun.status)} kind="last-run">
                  {job.lastRun.status}
                </Chip>
              )}
              {failStreak > 0 && (
                <span className={styles.streak} title={`${failStreak} consecutive failures`}>
                  <span className={styles.streakLabel}>Failures</span>
                  <Badge count={failStreak} tone="danger" />
                </span>
              )}
              {job.pausedBy && (
                <Chip tone={job.pausedBy === "fail_streak" ? "attention" : "neutral"} kind="paused-by">
                  {`paused: ${job.pausedBy}`}
                </Chip>
              )}
            </>
          ) : undefined
        }
        meta={
          <span className={styles.metaLine}>
            <span className={styles.mono}>{job.id}</span>
            <span className={styles.metaItem}>
              <span className={styles.mono}>{job.cron}</span>
              <span>{job.timezone}</span>
            </span>
            <span className={target.isExplicitRef ? styles.mono : undefined}>{target.label}</span>
            {nextMs !== null && nextIso !== undefined && (
              <span className={styles.metaItem}>
                <span>Next</span>
                {/* Timestamp collapses future instants (now - value < 10s) to "now",
                    so upcoming occurrences format with formatAbsoluteTime instead. */}
                <time className={styles.time} dateTime={new Date(nextMs).toISOString()} title={nextIso}>
                  {formatAbsoluteTime(nextMs, { now })}
                </time>
              </span>
            )}
            {lastRunEndedMs !== null && (
              <span className={styles.metaItem}>
                <span>Last</span>
                <Timestamp value={lastRunEndedMs} now={now} />
              </span>
            )}
          </span>
        }
        action={<Switch checked={job.enabled} onChange={NOOP_TOGGLE} disabled label="Enabled" />}
      />
    </li>
  );
}

export default function SchedulesPane({ paneId, focused }: PaneProps<SchedulesPaneParams>) {
  const { state, refresh } = useSchedules();
  const [now, setNow] = useState(() => Date.now());
  const ownerDocument = usePaneDocument();
  useVisibleInterval(
    () => setNow(Date.now()),
    NOW_TICK_MS,
    state.status === "ready" && state.jobs.length > 0,
    ownerDocument,
  );

  const warnings = keyedWarnings(state.warnings);

  return (
    <PaneScaffold
      title="Schedules"
      paneId={paneId}
      focused={focused}
      actions={
        <Button variant="quiet" size="sm" onClick={refresh} disabled={state.status === "loading"}>
          Refresh
        </Button>
      }
    >
      <div className={styles.content}>
        {state.status === "ready" && warnings.length > 0 && (
          <InlineNotice tone="danger" title="Schedule warnings">
            <div className={styles.warningList}>
              {warnings.map((warning) => (
                <p key={warning.key} className={styles.warningItem}>
                  {warning.text}
                </p>
              ))}
            </div>
          </InlineNotice>
        )}

        {state.status === "loading" && (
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

        {state.status === "ready" && state.jobs.length > 0 && (
          <ul className={styles.list} aria-label="Scheduled jobs">
            {state.jobs.map((job) => (
              <ScheduleJobListItem key={job.id} job={job} now={now} />
            ))}
          </ul>
        )}
      </div>
    </PaneScaffold>
  );
}

import type { ScheduleJobView, ScheduleRun } from "@evener/appwire-client";
import { friendlyErrorMessage, parseTimestampMs } from "@evener/appwire-client";
import Trash2 from "lucide-react/icons/trash";
import { useEffect, useRef, useState } from "react";
import { SessionRefLink } from "../../shell/SessionRefLink";
import {
  Badge,
  Button,
  Chip,
  type ChipTone,
  ConfirmDialog,
  formatAbsoluteTime,
  IconButton,
  InlineNotice,
  ListRow,
  Switch,
  Timestamp,
  useToasts,
} from "../../widgets";
import { ICON_STROKE } from "../../widgets/internal/iconStroke";
import { RunsDisclosure, runStatusTone } from "./RunsDisclosure";
import styles from "./schedulesPane.module.css";
import { type RunNowRefusalCause, runNowRefusalCause } from "./useSchedules";

type PendingRowAction = "toggle" | "run_now" | "delete" | null;

interface RowNotice {
  message: string;
  cause: RunNowRefusalCause | null;
}

function TrashIcon() {
  return <Trash2 size={12} strokeWidth={ICON_STROKE} nonScalingStroke aria-hidden="true" focusable="false" />;
}

function targetModeFor(session: string): { label: string; isExplicitRef: boolean } {
  const trimmed = session.trim();
  if (trimmed === "" || trimmed === "sticky") return { label: "sticky", isExplicitRef: false };
  if (trimmed === "fresh") return { label: "fresh", isExplicitRef: false };
  return { label: trimmed, isExplicitRef: true };
}

function activeRunTone(status: string): ChipTone {
  return status === "running" ? "alive" : "neutral";
}

function refusalMessageFor(cause: RunNowRefusalCause): string {
  return cause === "active_run"
    ? "A run is already active for this schedule."
    : "The target session is currently busy.";
}

export interface JobRowProps {
  job: ScheduleJobView;
  now: number;
  isReady?: boolean;
  onLoadRuns(id: string, limit: number, offset: number): Promise<ScheduleRun[]>;
  onRunNow(id: string): Promise<ScheduleRun>;
  onSetEnabled(id: string, enabled: boolean): Promise<void>;
  onDelete(id: string): Promise<void>;
}

export function JobRow({ job, now, isReady = true, onLoadRuns, onRunNow, onSetEnabled, onDelete }: JobRowProps) {
  const toasts = useToasts();
  const [pendingAction, setPendingAction] = useState<PendingRowAction>(null);
  const [rowNotice, setRowNotice] = useState<RowNotice | null>(null);
  const [confirmDeleteOpen, setConfirmDeleteOpen] = useState(false);
  const actionInFlightRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const displayName = job.name || job.id;
  const target = targetModeFor(job.session);
  const activeRunRef = job.activeRun?.ref?.trim() ?? "";
  const targetSessionRef = job.targetSession?.trim() ?? "";
  const jobCwd = job.cwd?.trim() ?? "";
  const jobModel = job.model?.trim() ?? "";
  const jobEffort = job.effort?.trim() ?? "";
  const jobPrompt = job.prompt?.trim() ?? "";
  const effectivelyEnabled = job.enabled && !job.pausedBy;
  const nextIso = effectivelyEnabled ? job.nextOccurrences?.[0] : undefined;
  const nextMs = parseTimestampMs(nextIso);
  const lastRunEndedMs = parseTimestampMs(job.lastRun?.endedAt);
  const failStreak = job.failStreak ?? 0;

  const hasChips =
    job.activeRun !== undefined ||
    job.lastRun !== undefined ||
    job.pending !== undefined ||
    failStreak > 0 ||
    Boolean(job.pausedBy);

  async function handleToggle(nextEnabled: boolean) {
    if (actionInFlightRef.current) return;
    actionInFlightRef.current = true;
    setPendingAction("toggle");
    setRowNotice(null);
    try {
      await onSetEnabled(job.id, nextEnabled);
    } catch (err: unknown) {
      if (mountedRef.current) setRowNotice({ message: friendlyErrorMessage(err), cause: null });
    } finally {
      actionInFlightRef.current = false;
      if (mountedRef.current) setPendingAction(null);
    }
  }

  async function handleRunNow() {
    if (actionInFlightRef.current) return;
    actionInFlightRef.current = true;
    setPendingAction("run_now");
    setRowNotice(null);
    try {
      await onRunNow(job.id);
      toasts.push("success", `Started ${displayName}`, "schedule-run-started");
    } catch (err: unknown) {
      const cause = runNowRefusalCause(err);
      if (mountedRef.current) {
        setRowNotice({
          message: cause !== null ? refusalMessageFor(cause) : friendlyErrorMessage(err),
          cause,
        });
      }
    } finally {
      actionInFlightRef.current = false;
      if (mountedRef.current) setPendingAction(null);
    }
  }

  function handleOpenDelete() {
    if (actionInFlightRef.current) return;
    setRowNotice(null);
    setConfirmDeleteOpen(true);
  }

  async function handleConfirmDelete() {
    if (actionInFlightRef.current) return;
    actionInFlightRef.current = true;
    setPendingAction("delete");
    setRowNotice(null);
    try {
      await onDelete(job.id);
      if (mountedRef.current) setConfirmDeleteOpen(false);
      toasts.push("success", `Deleted ${displayName}`, "schedule-deleted");
    } catch (err: unknown) {
      if (mountedRef.current) {
        setConfirmDeleteOpen(false);
        setRowNotice({ message: friendlyErrorMessage(err), cause: null });
      }
    } finally {
      actionInFlightRef.current = false;
      if (mountedRef.current) setPendingAction(null);
    }
  }

  return (
    <li className={styles.rowItem} aria-label={displayName}>
      <ListRow
        variant="plain"
        label={<span className={styles.jobName}>{displayName}</span>}
        chips={
          hasChips ? (
            <>
              {job.activeRun !== undefined && (
                <>
                  <Chip tone={activeRunTone(job.activeRun.status)} kind="active-run">
                    {job.activeRun.status}
                  </Chip>
                  {activeRunRef !== "" && <SessionRefLink sessionRef={activeRunRef} />}
                </>
              )}
              {job.lastRun !== undefined && (
                <Chip tone={runStatusTone(job.lastRun.status)} kind="last-run">
                  {job.lastRun.status}
                </Chip>
              )}
              {job.pending !== undefined && (
                <Chip tone="neutral" kind="pending">
                  {job.pending.reason || "pending"}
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
            {target.isExplicitRef ? (
              <SessionRefLink sessionRef={target.label} />
            ) : target.label === "sticky" && targetSessionRef !== "" ? (
              <span className={styles.metaItem}>
                <span>sticky</span>
                <SessionRefLink sessionRef={targetSessionRef} />
              </span>
            ) : (
              <span>{target.label}</span>
            )}
            {nextMs !== undefined && nextIso !== undefined && (
              <span className={styles.metaItem}>
                <span>Next</span>
                {/* Timestamp collapses future instants (now - value < 10s) to "now",
                    so upcoming occurrences format with formatAbsoluteTime instead. */}
                <time className={styles.time} dateTime={new Date(nextMs).toISOString()} title={nextIso}>
                  {formatAbsoluteTime(nextMs, { now })}
                </time>
              </span>
            )}
            {lastRunEndedMs !== undefined && (
              <span className={styles.metaItem}>
                <span>Last</span>
                <Timestamp value={lastRunEndedMs} now={now} />
              </span>
            )}
          </span>
        }
        action={
          <Switch
            checked={effectivelyEnabled}
            pending={pendingAction === "toggle"}
            disabled={pendingAction !== null && pendingAction !== "toggle"}
            onChange={(next) => void handleToggle(next)}
            label="Enabled"
          />
        }
      />

      {(jobCwd !== "" || jobModel !== "" || jobPrompt !== "") && (
        <div className={styles.jobDetails}>
          {(jobCwd !== "" || jobModel !== "") && (
            <div className={styles.metaLine}>
              {jobCwd !== "" && <span className={styles.mono}>{jobCwd}</span>}
              {jobModel !== "" && (
                <span className={styles.mono}>{jobEffort !== "" ? `${jobModel} (${jobEffort})` : jobModel}</span>
              )}
            </div>
          )}
          {jobPrompt !== "" && <p className={styles.promptText}>{jobPrompt}</p>}
        </div>
      )}

      <div className={styles.rowActions}>
        <Button variant="secondary" size="xs" disabled={pendingAction !== null} onClick={() => void handleRunNow()}>
          Run now
        </Button>
        <IconButton
          label={`Delete ${displayName}`}
          icon={<TrashIcon />}
          variant="danger"
          size="xs"
          disabled={pendingAction !== null}
          onClick={handleOpenDelete}
        />
      </div>

      {rowNotice !== null && (
        <div className={styles.rowNotice}>
          <InlineNotice tone="danger" data-refusal-cause={rowNotice.cause ?? undefined}>
            {rowNotice.message}
          </InlineNotice>
        </div>
      )}

      {job.lastNotice !== undefined && (
        <div
          className={styles.rowNotice}
          data-notice-kind={job.lastNotice.kind}
          data-notice-reason={job.lastNotice.reason || undefined}
        >
          <InlineNotice tone={job.lastNotice.kind === "blocked" ? "danger" : "neutral"}>
            {[job.lastNotice.kind, job.lastNotice.reason].filter(Boolean).join(" · ")}
            {job.lastNotice.error ? `: ${job.lastNotice.error}` : ""}
          </InlineNotice>
        </div>
      )}

      <div className={styles.runsSection}>
        <RunsDisclosure
          jobId={job.id}
          jobName={displayName}
          latestRunId={job.lastRun?.runId}
          keepRuns={job.keepRuns}
          isReady={isReady}
          now={now}
          onLoadRuns={onLoadRuns}
        />
      </div>

      <ConfirmDialog
        open={confirmDeleteOpen}
        title={`Delete ${displayName}?`}
        confirmLabel="Delete"
        pendingLabel="Deleting…"
        destructive
        busy={pendingAction === "delete"}
        onConfirm={() => void handleConfirmDelete()}
        onCancel={() => {
          if (pendingAction !== "delete") setConfirmDeleteOpen(false);
        }}
      >
        {job.activeRun !== undefined
          ? target.label === "fresh"
            ? `Remove "${job.id}.toml" and cancel its active run?`
            : `Remove "${job.id}.toml" and cancel its active run? The shared session's active turn will be interrupted.`
          : `Remove "${job.id}.toml"?`}
      </ConfirmDialog>
    </li>
  );
}

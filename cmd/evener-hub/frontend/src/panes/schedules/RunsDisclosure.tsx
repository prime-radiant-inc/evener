import type { ScheduleRun } from "@evener/appwire-client";
import { formatElapsed, friendlyErrorMessage, parseTimestampMs } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { SessionRefLink } from "../../shell/SessionRefLink";
import { Button, Chip, type ChipTone, Disclosure, EmptyState, InlineNotice, Skeleton, Timestamp } from "../../widgets";
import styles from "./schedulesPane.module.css";

export const RUNS_PAGE_SIZE = 20;

export function runStatusTone(status: string): ChipTone {
  return status === "succeeded" ? "alive" : status === "failed" || status === "interrupted" ? "danger" : "neutral";
}

export interface RunsDisclosureProps {
  jobId: string;
  jobName: string;
  latestRunId?: string;
  keepRuns?: number;
  isReady?: boolean;
  now: number;
  onLoadRuns(id: string, limit: number, offset: number): Promise<ScheduleRun[]>;
}

export function RunsDisclosure({
  jobId,
  jobName,
  latestRunId,
  keepRuns,
  isReady = true,
  now,
  onLoadRuns,
}: RunsDisclosureProps) {
  const [open, setOpen] = useState(false);
  const [runs, setRuns] = useState<ScheduleRun[]>([]);
  const [status, setStatus] = useState<"idle" | "loading" | "ready" | "error">("idle");
  const [error, setError] = useState<string | null>(null);
  const generationRef = useRef(0);

  const load = useCallback(async () => {
    const generation = ++generationRef.current;
    setStatus("loading");
    setError(null);
    try {
      const limit = Math.min(keepRuns || RUNS_PAGE_SIZE, 100);
      const page = await onLoadRuns(jobId, limit, 0);
      if (generationRef.current !== generation) return;
      setRuns(page);
      setStatus("ready");
    } catch (err: unknown) {
      if (generationRef.current !== generation) return;
      setError(friendlyErrorMessage(err));
      setStatus("error");
    }
  }, [jobId, keepRuns, onLoadRuns]);
  const retry = (
    <Button variant="secondary" size="sm" onClick={() => void load()}>
      Retry
    </Button>
  );

  // biome-ignore lint/correctness/useExhaustiveDependencies: latestRunId is a reload trigger, not read in the effect
  useEffect(() => {
    if (open && isReady) void load();
  }, [open, isReady, latestRunId, load]);

  return (
    <Disclosure
      open={open}
      onOpenChange={setOpen}
      variant="quiet"
      summary="Run history"
      summaryAriaLabel={() => `Run history for ${jobName}`}
    >
      <div className={styles.runsBody}>
        {status === "loading" && runs.length === 0 && <Skeleton lines={2} />}
        {status === "error" && (
          <InlineNotice tone="danger" action={retry}>
            {error ?? "Could not load run history."}
          </InlineNotice>
        )}
        {status === "ready" && runs.length === 0 && <EmptyState size="compact" reason="empty" title="No runs yet" />}
        {runs.length > 0 && (
          <ul className={styles.runsList} aria-label={`Run history for ${jobName}`}>
            {runs.map((run) => {
              const slotMs = parseTimestampMs(run.slot);
              const startMs = parseTimestampMs(run.startedAt);
              const endMs = parseTimestampMs(run.endedAt);
              const duration = startMs !== undefined && endMs !== undefined ? formatElapsed(endMs - startMs) : null;
              return (
                <li key={run.runId} className={styles.runItem} aria-label={run.runId}>
                  <span className={styles.runMeta}>
                    {slotMs !== undefined && <Timestamp value={slotMs} now={now} />}
                    <Chip tone={runStatusTone(run.status)} kind="run-status">
                      {run.status}
                    </Chip>
                    {run.manual && (
                      <Chip tone="neutral" variant="quiet" kind="manual">
                        manual
                      </Chip>
                    )}
                    {duration !== null && <span className={styles.mono}>{duration}</span>}
                    {run.reason && <span className={styles.mono}>{run.reason}</span>}
                    {run.ref && <SessionRefLink sessionRef={run.ref} />}
                    <span className={styles.runId}>{run.runId}</span>
                  </span>
                  {run.error && <p className={styles.runError}>{run.error}</p>}
                </li>
              );
            })}
          </ul>
        )}
      </div>
    </Disclosure>
  );
}

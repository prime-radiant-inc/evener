import type { ScheduleRun } from "@evener/appwire-client";
import { friendlyErrorMessage } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { paneToURL } from "../../shell/routing";
import { openSessionByRef } from "../../shell/sessionPlacement";
import { Button, Chip, type ChipTone, Disclosure, EmptyState, InlineNotice, Skeleton, Timestamp } from "../../widgets";
import styles from "./schedulesPane.module.css";

export const RUNS_PAGE_SIZE = 20;

const STATUS_TONE: Record<string, ChipTone> = {
  succeeded: "alive",
  failed: "danger",
  interrupted: "danger",
};

function runStatusTone(status: string): ChipTone {
  return STATUS_TONE[status] ?? "neutral";
}

function parseIsoMs(iso: string | undefined): number | null {
  if (!iso) return null;
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? null : ms;
}

function formatRunDuration(startedAt: string | undefined, endedAt: string | undefined): string | null {
  const startMs = parseIsoMs(startedAt);
  const endMs = parseIsoMs(endedAt);
  if (startMs === null || endMs === null) return null;
  const elapsedMs = Math.max(0, endMs - startMs);
  if (elapsedMs < 1000) return "<1s";
  const totalSeconds = Math.floor(elapsedMs / 1000);
  if (totalSeconds < 60) return `${totalSeconds}s`;
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  if (minutes < 60) return seconds === 0 ? `${minutes}m` : `${minutes}m ${seconds}s`;
  const hours = Math.floor(minutes / 60);
  const remainingMinutes = minutes % 60;
  return remainingMinutes === 0 ? `${hours}h` : `${hours}h ${remainingMinutes}m`;
}

export interface RunsDisclosureProps {
  jobId: string;
  jobName: string;
  latestRunId?: string;
  now: number;
  onLoadRuns(id: string, limit: number, offset: number): Promise<ScheduleRun[]>;
}

type RunsLoadStatus = "idle" | "loading" | "ready" | "error";

export function RunsDisclosure({ jobId, jobName, latestRunId, now, onLoadRuns }: RunsDisclosureProps) {
  const [open, setOpen] = useState(false);
  const [runs, setRuns] = useState<ScheduleRun[]>([]);
  const [status, setStatus] = useState<RunsLoadStatus>("idle");
  const [loadingMore, setLoadingMore] = useState(false);
  const [hasMore, setHasMore] = useState(false);
  const [nextOffset, setNextOffset] = useState(0);
  const [error, setError] = useState<string | null>(null);

  const loadedRef = useRef(false);
  const inFlightRef = useRef(false);
  const generationRef = useRef(0);
  const lastSeenRunIdRef = useRef(latestRunId);
  const openRef = useRef(open);
  openRef.current = open;

  useEffect(() => {
    return () => {
      generationRef.current += 1;
    };
  }, []);

  const loadPage = useCallback(
    async (offset: number, append: boolean) => {
      if (inFlightRef.current) return;
      inFlightRef.current = true;
      const generation = generationRef.current + 1;
      generationRef.current = generation;

      setError(null);
      if (append) {
        setLoadingMore(true);
      } else {
        setStatus("loading");
      }

      try {
        const page = await onLoadRuns(jobId, RUNS_PAGE_SIZE, offset);
        if (generationRef.current !== generation) return;
        loadedRef.current = true;
        setHasMore(page.length === RUNS_PAGE_SIZE);
        setNextOffset(offset + page.length);
        setRuns((prev) => {
          if (!append) return page;
          const seen = new Set(prev.map((run) => run.runId));
          return [...prev, ...page.filter((run) => !seen.has(run.runId))];
        });
        setStatus("ready");
      } catch (err: unknown) {
        if (generationRef.current !== generation) return;
        setError(friendlyErrorMessage(err));
        if (!append) setStatus("error");
      } finally {
        if (generationRef.current === generation) {
          inFlightRef.current = false;
          setLoadingMore(false);
        }
      }
    },
    [jobId, onLoadRuns],
  );

  useEffect(() => {
    if (lastSeenRunIdRef.current === latestRunId) return;
    lastSeenRunIdRef.current = latestRunId;
    if (!loadedRef.current && !inFlightRef.current) return;
    loadedRef.current = false;
    setHasMore(false);
    setNextOffset(0);
    setLoadingMore(false);
    if (openRef.current) {
      generationRef.current += 1;
      inFlightRef.current = false;
      void loadPage(0, false);
    }
  }, [latestRunId, loadPage]);

  function handleOpenChange(nextOpen: boolean) {
    setOpen(nextOpen);
    if (nextOpen && !loadedRef.current && !inFlightRef.current) {
      void loadPage(0, false);
    }
  }

  return (
    <Disclosure
      open={open}
      onOpenChange={handleOpenChange}
      variant="quiet"
      summary="Run history"
      summaryAriaLabel={() => `Run history for ${jobName}`}
    >
      <div className={styles.runsBody}>
        {status === "loading" && runs.length === 0 && <Skeleton lines={2} />}

        {status === "error" && runs.length === 0 && (
          <InlineNotice
            tone="danger"
            action={
              <Button variant="secondary" size="sm" onClick={() => void loadPage(0, false)}>
                Retry
              </Button>
            }
          >
            {error ?? "Could not load run history."}
          </InlineNotice>
        )}

        {status === "ready" && runs.length === 0 && <EmptyState size="compact" reason="empty" title="No runs yet" />}

        {runs.length > 0 && (
          <ul className={styles.runsList} aria-label={`Run history for ${jobName}`}>
            {runs.map((run) => {
              const slotMs = parseIsoMs(run.slot);
              const duration = formatRunDuration(run.startedAt, run.endedAt);
              const collapsed = run.collapsedCount ?? 0;
              const runRef = run.ref?.trim() ?? "";
              const sessionUrl = runRef ? (paneToURL("session", { ref: runRef }) ?? undefined) : undefined;

              return (
                <li key={run.runId} className={styles.runItem} aria-label={run.runId}>
                  <span className={styles.runMeta}>
                    {slotMs !== null && <Timestamp value={slotMs} now={now} />}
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
                    {collapsed > 0 && (
                      <Chip tone="neutral" variant="quiet" kind="collapsed">
                        {`+${collapsed} collapsed`}
                      </Chip>
                    )}
                    {runRef && (
                      <a
                        className={styles.sessionLink}
                        href={sessionUrl}
                        onClick={(event) => {
                          if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) {
                            return;
                          }
                          event.preventDefault();
                          openSessionByRef(runRef);
                        }}
                      >
                        {runRef}
                      </a>
                    )}
                    <span className={styles.runId}>{run.runId}</span>
                  </span>
                  {run.error && <p className={styles.runError}>{run.error}</p>}
                </li>
              );
            })}
          </ul>
        )}

        {error !== null && runs.length > 0 && (
          <InlineNotice
            tone="danger"
            action={
              <Button variant="secondary" size="sm" onClick={() => void loadPage(nextOffset, true)}>
                Retry
              </Button>
            }
          >
            {error}
          </InlineNotice>
        )}

        {hasMore && (
          <div className={styles.loadMore}>
            <Button variant="quiet" size="sm" disabled={loadingMore} onClick={() => void loadPage(nextOffset, true)}>
              {loadingMore ? "Loading…" : "Load more"}
            </Button>
          </div>
        )}
      </div>
    </Disclosure>
  );
}

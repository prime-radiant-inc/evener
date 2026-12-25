// fetchLatestJobTail reads the last few lines of a job's output through
// the existing evener/jobs/output RPC, bounded to a small page so the
// fetch stays cheap and the render compact. The response carries the
// job's owner-authoritative projection (the same shape evener/jobs/get
// returns), so a reader of the tail also holds the status/settlement
// facts in one call. The callers decide cadence: the hover card reads
// once on mount; the transcript's backgrounded shell row reads on
// expand, on a live tick, and once at settlement if the last read
// was still live. Rejects on any read failure; until a read lands the
// caller falls back to the entity-view row / byte count.
import {
  type ActivityJob,
  type AnsiLine,
  isMethodNotFound,
  isThreadNotFound,
  mutationErrorData,
  parseActivityJob,
  parseAnsiByteRows,
  parseJobOutputPage,
  refusedBeforeRunning,
} from "@evener/appwire-client";
import { createDocumentReadDemand } from "@evener/appwire-client/docContent";
import { threadsStore } from "../../../stores/threads";

const TAIL_MAX_BYTES = 512;
const TAIL_MAX_LINES = 3;

export type LatestJobTail = { tail: AnsiLine[]; job?: ActivityJob };

export async function fetchLatestJobTail(
  jobId: string,
  ownerRef: string,
  isCurrent: () => boolean,
): Promise<LatestJobTail> {
  const data = await threadsStore.getState().jobOutput(ownerRef, jobId, undefined, TAIL_MAX_BYTES, isCurrent);
  const page = parseJobOutputPage(data);
  if (page === null) throw new Error("malformed output payload");
  const parsed = parseAnsiByteRows(page.bytes, page.offsetBytes);
  const tail = parsed.rows.slice(-TAIL_MAX_LINES).map((row) => row.line);
  const job = parseActivityJob(data.job);
  return { tail, job: job ?? undefined };
}

// The job or its session is gone, or the hub cannot serve this read at all:
// asking again gets the same answer.
function refusedForGood(error: unknown): boolean {
  return (
    refusedBeforeRunning(error) ||
    isMethodNotFound(error) ||
    isThreadNotFound(error) ||
    mutationErrorData(error)?.mutationOutcome === "targetDeleted"
  );
}

// readLatestJobTail delivers one tail read to a surface that stays open,
// repeating a failed read with growing pauses until it lands or is refused
// for good. A failure delivers nothing: the surface keeps what it shows.
// The returned function retires the read.
export function readLatestJobTail(
  jobId: string,
  ownerRef: string,
  onRead: (latest: LatestJobTail) => void,
): () => void {
  const demand = createDocumentReadDemand(async (attempt) => {
    try {
      const latest = await fetchLatestJobTail(jobId, ownerRef, attempt.isCurrent);
      if (attempt.isCurrent()) onRead(latest);
      return "success";
    } catch (error) {
      return refusedForGood(error) ? "terminal" : "transient";
    }
  });
  demand.setActive(true);
  return demand.dispose;
}

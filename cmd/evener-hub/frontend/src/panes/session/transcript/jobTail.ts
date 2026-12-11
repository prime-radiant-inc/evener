// fetchLatestJobTail reads the last few lines of a job's output through
// the existing evener/jobs/output RPC, bounded to a small page so the
// fetch stays cheap and the render compact. The response carries the
// job's owner-authoritative projection (the same shape evener/jobs/get
// returns), so a reader of the tail also holds the status/settlement
// facts in one call. The callers decide cadence: the hover card fetches
// once on mount; the transcript's backgrounded shell row fetches on
// expand and on the activity-tree refresh while live + expanded, freezing
// at settlement (the caller stops re-fetching when the response's
// job.terminal is true). Returns null on any read failure — the caller
// falls back to the entity-view row / byte count.
import {
  type ActivityJob,
  type AnsiLine,
  parseActivityJob,
  parseAnsiByteRows,
  parseJobOutputPage,
} from "@evener/appwire-client";
import { threadsStore } from "../../../stores/threads";

const TAIL_MAX_BYTES = 512;
const TAIL_MAX_LINES = 3;

export type LatestJobTail = { tail: AnsiLine[]; job?: ActivityJob };

export async function fetchLatestJobTail(jobId: string, ownerRef: string): Promise<LatestJobTail | null> {
  try {
    const data = await threadsStore.getState().jobOutput(ownerRef, jobId, undefined, TAIL_MAX_BYTES, () => true);
    const page = parseJobOutputPage(data);
    if (page === null) return null;
    const parsed = parseAnsiByteRows(page.bytes, page.offsetBytes);
    const tail = parsed.rows.slice(-TAIL_MAX_LINES).map((row) => row.line);
    const job = parseActivityJob(data.job);
    return { tail, job: job ?? undefined };
  } catch {
    return null;
  }
}

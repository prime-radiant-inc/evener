import type { AnsiLine, AppwireClientLike, JobActivityJob } from "@evener/appwire-client";
import { connectJobOutputPeer, type JobOutputPeer } from "@evener/appwire-client/testing/jobOutputPeer";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { fetchLatestJobTail } from "./jobTail";

// The latest-page read scripts the response with the job metadata the wire
// now carries, so the tail fetch answers "what is it doing now?" and
// "what did I launch?" in one call.
const OWNER_REF = "local:owner";
const JOB_ID = "job_owner_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5";

const LIVE_JOB: JobActivityJob = {
  jobId: JOB_ID,
  ownerSessionId: "owner",
  ownerRef: OWNER_REF,
  transcriptRef: "local:owner",
  type: "shell",
  status: "running",
  terminal: false,
  background: true,
  hasOutput: true,
  description: "Containerized TB 4.1 targeted n≥5 paired AB/BA on galaxy's-edge (1/3)",
  command: 'ssh "$SSH_OPTS[@]" "jesse@galaxy\'s-edge" \'…\'',
  startedAt: "2026-12-06T11:59:15Z",
  outputBytes: 13132,
};

const SETTLED_JOB: JobActivityJob = {
  ...LIVE_JOB,
  status: "completed",
  terminal: true,
  endedAt: "2026-12-06T12:07:33Z",
  exitCode: 0,
};

let peer: JobOutputPeer;
let client: AppwireClientLike;

beforeEach(async () => {
  ({ client, peer } = await connectJobOutputPeer());
  connectionStore.setState({ state: "ready", client });
});

afterEach(() => {
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
});

const lineText = (line: AnsiLine) => line.map((run) => run.text).join("");

test("returns the latest tail lines and job metadata for a live job", async () => {
  const resultPromise = fetchLatestJobTail(JOB_ID, OWNER_REF);
  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: "LANE 1/3: codex-jesse-fsck.com/gpt-6.2-sol (30 trials)\n[trial 1/5] arm=A task=git-bisect PASS (38s)\n[trial 2/5] arm=B task=git-bisect PASS (41s)\n[trial 3/5] arm=A task=git-bisect running…\n",
    job: LIVE_JOB,
  });
  const result = await resultPromise;
  expect(result).not.toBeNull();
  expect(result?.job).toEqual(LIVE_JOB);
  // Four scripted lines, a three-line tail: the fetch keeps the LAST rows,
  // so the first line falls off. The oracle is the scripted fixture, and
  // the assertion rides the runs' joined text, never the AnsiRun styling.
  expect(result?.tail.length).toBe(3);
  expect(result?.tail.map(lineText)).toEqual([
    "[trial 1/5] arm=A task=git-bisect PASS (38s)",
    "[trial 2/5] arm=B task=git-bisect PASS (41s)",
    "[trial 3/5] arm=A task=git-bisect running…",
  ]);
});

test("returns the final tail and terminal metadata for a settled job", async () => {
  const resultPromise = fetchLatestJobTail(JOB_ID, OWNER_REF);
  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 60,
    totalBytes: 60,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: "pair 1/5 done.\npair 3/5 done.\npair 4/5 done.\npair 5/5 done.\n",
    job: SETTLED_JOB,
  });
  const result = await resultPromise;
  expect(result).not.toBeNull();
  expect(result?.job).toEqual(SETTLED_JOB);
  expect(result?.tail.length).toBe(3);
  expect(result?.tail.map(lineText)).toEqual(["pair 3/5 done.", "pair 4/5 done.", "pair 5/5 done."]);
});

test("returns null when the tail sits inside the pruned region", async () => {
  const resultPromise = fetchLatestJobTail(JOB_ID, OWNER_REF);
  const output = await peer.request("evener/jobs/output");
  peer.fail(output, "jobOutputPruned", { retainedStartBytes: 100, totalBytes: 200 }, -32014);
  const result = await resultPromise;
  expect(result).toBeNull();
});

test("returns the readable suffix when earlier output was pruned away", async () => {
  const resultPromise = fetchLatestJobTail(JOB_ID, OWNER_REF);
  const output = await peer.request("evener/jobs/output");
  // A successful latest read from a job whose retention floor clipped its
  // prefix: the page describes the retained window, not the whole log, and
  // the tail is its own last lines.
  peer.reply(output, {
    offsetBytes: 120,
    bytesReturned: 60,
    totalBytes: 180,
    retainedStartBytes: 120,
    encoding: "utf8",
    data: "pair 2/5 done.\npair 3/5 done.\npair 4/5 done.\npair 5/5 done.\n",
    job: SETTLED_JOB,
  });
  const result = await resultPromise;
  expect(result?.job).toEqual(SETTLED_JOB);
  expect(result?.tail.map(lineText)).toEqual(["pair 3/5 done.", "pair 4/5 done.", "pair 5/5 done."]);
});

test("returns null on an unresolved scope (a torn journal tail)", async () => {
  const resultPromise = fetchLatestJobTail(JOB_ID, OWNER_REF);
  const output = await peer.request("evener/jobs/output");
  peer.fail(output, "scope unresolved");
  const result = await resultPromise;
  expect(result).toBeNull();
});

test("returns null when the read fails", async () => {
  const resultPromise = fetchLatestJobTail(JOB_ID, OWNER_REF);
  const output = await peer.request("evener/jobs/output");
  peer.fail(output, "read failed");
  const result = await resultPromise;
  expect(result).toBeNull();
});

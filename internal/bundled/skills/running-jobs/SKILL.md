---
name: running-jobs
description: Use when delegating work, running background or detached jobs, or setting job watches.
user-invocable: false
---
# Running jobs and delegates

Check `job_list` for duplicate work. Keep CI and deployment waits in
your own session. Ask sandboxed delegates to return findings in their
result. Check `resumable` before following up.

## Native delegates

Read `job_status`. The flag `needs_attention` means the delegate
has input, which may require no user action. Read `last_outcome`,
the report, or the session `transcript_ref`.
`attention_consumed_without_report` means the delegate handled
a notice quietly. Expect no new report. Native delegates normally
wait for their managed shell jobs.

## ACP delegates

With ACP, reply and end turns through the harness. There is no
`communicate`. As a child, run needed commands in the foreground.
You have no `job_watch` or automatic wake. Collect final results
before ending the turn. If a command moves to the background and
remains unfinished, report the job ID and pending status to the parent.

- Call `delegate_read` with no arguments for each child's `latest_run`.
  Pass it as `run` for `phase`, `resumable`, and any outcome and report.
  Page with `next_cursor` as `cursor` and the same `run`. If `truncated`,
  check the transcript even after the last page.
- After the latest run settles, use `delegate_send` once with `child_id`,
  that run as `after_run`, a `brief` and a fresh `request_id`. Omit `to`
  and `input_mode`. To retry a lost reply, repeat all arguments exactly.
  For `delegate_stop`, pass the intended run receipt as `after_run`.

## Shell jobs

Run builds and tests bare. Piping to `head` or `tail` loses evidence.
Check `job_status` before stopping a quiet job. High `quiet_for_ms`
can mean buffering. `job_stop` retains output. Search the `job:` ref
with `read_transcript(transcript_ref, output_match=<regex>, context_lines=5)`
or, in code mode, `tools.read_transcript({transcript_ref, output_match, context_lines})`.

Reading output creates no watch. The owner's final status read can
consume the completion notice. Ask the owner to relay results. For
ACP children use the report or retained `job:` output. With native
delegates, watch `events: ["job.notification"]` on a granted `parent`
or running direct delegate. Recheck your job after registration and
on any signal. A later completion can replace an earlier frame.

Keep requested services running. Stop unneeded helpers. In one-shot runs,
use `job_watch(operation="create", source=<job_id>, progress_interval_ms=180000)`
to wait for completion. Use `output_match` for readiness.

## Wait without reporting early

Finish independent work first. With a result tool, choose by purpose.

- Wait for a managed job with
  `{"content":"Waiting for tests.","next":"log_quietly_and_end_turn"}`.
  Omit `output`. If refused, check what can wake you. Start missing
  work or report what you know.
- Update with `send_and_continue`.
- Report with `send_and_end_turn` (default), including observer
  readiness after installing a watch. A watch alone can't replace
  a required report.

One-shot runs and their delegates refuse timers. Give a persistent
session the timing and purpose.

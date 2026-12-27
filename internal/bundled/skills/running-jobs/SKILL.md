---
name: running-jobs
description: Use when delegating work, running background or detached jobs, or setting job watches.
user-invocable: false
---
# Running jobs and delegates

- Check for duplicate work before starting a job or delegate. Use `job_list` for managed jobs and native delegates. Finish independent work before yielding.
- For a native delegate, `job_status` sets `needs_attention` when the delegate has input to handle. The flag alone calls for no user action. Read `last_outcome` to learn how the run ended. For findings, read the report or follow the delegate's `transcript_ref`. The reason `attention_consumed_without_report` means the delegate handled a notification quietly. Expect no new report from that run.
- For ACP delegation, call `delegate_read` without arguments to find each child's `latest_run`. Pass that value as `run` to read that run's `phase`, `resumable`, and, after settlement, its outcome and any report text. If you get `next_cursor`, pass it as `cursor` with the same `run` to read the next page. A `truncated` report can omit text even after the last page. Check the child's transcript before quoting it as complete.
- Check `resumable` before following up with either kind of delegate.
- Keep long external waits (CI, deploys) in your own session. A native delegate normally waits for its managed shell jobs before finishing. An ACP delegate can finish as soon as the harness turn ends. As a delegated ACP child, run commands whose results you need in the foreground. You have no `job_watch` or automatic wake.
- As the parent of an ACP child, reserve `delegate_send` for one follow-up after the latest run settles. Pass `child_id`, that run as `after_run`, a `brief`, and a fresh `request_id`. Omit `input_mode` and `to`. If you still want the operation after a lost reply, repeat all original arguments including the ID. To cancel a run, use its exact receipt as `after_run` in `delegate_stop`. The latest run may have changed.
- Keep user-requested services and needed checks alive across turns; stop unneeded helpers before reporting. In one-shot (`TurnEndsProcess`) runs, attach `job_watch(operation="create", source=<job_id>, progress_interval_ms=180000)` to keep a background shell alive until completion (reserve `output_match` for waking on a specific output condition).
- Inspect quiet shell jobs with `job_status` before stopping (`job_stop` retains output). Run builds, tests, and linters bare—never pipe to `head`/`tail` (pipes destroy the retained transcript without saving context, since Evener already sends a bounded digest); diagnose failures with `read_transcript(transcript_ref, output_match=<regex>, context_lines=5)` when your session serves that tool directly, or inside `run_code` as `tools.read_transcript({transcript_ref, output_match, context_lines})` when it serves the reader only in code mode. Have sandboxed delegates return findings in their result rather than `artifacts_dir`.

## Check progress

Use `job_list` to find visible work and `job_status` for one ID.
A long `quiet_for_ms` can mean a command is buffering its output.
Read the `transcript_ref` for evidence. For a native delegate,
use its session ref. A `job:` ref names shell output.

A transcript read creates no watch. The owner normally gets the
completion notice. An owner who reads the final shell status can
consume that notice. If you have `job_watch`, use `output_match`
on the job for a readiness message. To watch another session's shell
completions, use `events: ["job.notification"]` on a granted
`parent` or direct delegate source. Check the job ID in the frame.

## Wait without reporting early

With an ACP harness, send replies and end turns through the harness.
Its Evener tool host omits `communicate`.

If your session offers a result tool, choose the call by what
remains to do.

- When a managed test job is your only remaining work, use
  `{"content":"Waiting for the integration tests.","next":"log_quietly_and_end_turn"}`.
  Omit `output`. If the wait fails, check what can wake you. Start
  missing work or report what you know.
- Use `send_and_continue` for an update when you have more work this
  turn.
- The default, `send_and_end_turn`, offers a final result. Use it
  for an observer's readiness report once the watch is installed.

One-shot runs and their delegates refuse timers. Hand the requested
timing and purpose to a persistent session. A standing watch alone
can't replace a delegate's required report.

# job-nested-visibility — list, read, and stop a delegate's shell job

Check that the parent can find and stop a direct delegate's running shell
job and still read its retained output after both the job and the
delegate's turn finish. The parent receives journal events. The shell's
output stays with the owner.

## Pre-state

Use [an isolated hub](../../docs/developing-evener/agentic-testing.md)
with durable state and a fresh working directory. Start an Evener session
with direct tools, the default `communicate` tool, and delegation enabled.
Run the parent and its direct child in the same process.

## Steps

Give the parent this task.

> 1. Call `delegate` with the following `prompt`. “Start one background
>    `shell` job with description `nested-probe` and command
>    `printf 'NEST_TOKEN_1\n' && sleep 300 && printf 'NEST_TOKEN_2\n'`.
>    Send me `NESTED_JOB` and its complete job ID with `communicate`,
>    `next: "send_and_continue"`. Yield quietly while it runs. After the
>    shell ends, report its outcome. Never restart the command.”
> 2. When the ID arrives, call `job_list` with no arguments, then with
>    `include_nested: true`. Save both listings. Read the shell output
>    with `read_transcript` using `job:` followed by the reported ID.
> 3. If the nested job is running, call `job_stop` with that `job_id` and
>    `max_wait_ms: 5000`. Save the result. Report any failure to stop it.
> 4. After the child reports the outcome, use the same `job:` ref to read
>    the retained output. Summarize the evidence and end your turn.

Use a mid-turn update to pass the ID. A delegate can remain busy while
it owns a running shell. Waiting for a final report before requesting
the stop can let the command finish on its own.

## Expected

- The default list shows the delegate. The nested list adds the running
  shell under exactly the ID the child sent. Compare the actual
  list output in the transcript. `agent/internal/supervision/delegatetree/tool_format.go#FormatJobList`
  omits lineage fields from `agent/internal/supervision/delegatetree/tool_format.go#JobListEntry`.
  Verify those separately below.
- The first read shows a running shell. Look for `NEST_TOKEN_1` inside
  the output block. Both tokens appear in the command, so a match on
  the entire response proves nothing.
- `agent/job_shell.go#stopNestedOrLocal` routes the request to
  the live direct owner (`:385-394`). Expect `cancelled` and `stopped_by_parent` for
  a confirmed stop. The tool returns a text summary. A `stop_pending`
  reason leaves the result uncertain. Check the owner journal after
  settlement. A missing owner or a job that finished on its own means
  the run did not exercise a live stop.
- The terminal read still returns `NEST_TOKEN_1` and omits
  `NEST_TOKEN_2` from the output block. The shell notification belongs
  to the child. The parent receives the delegate's report.

## Doctor audit

From the repository root, use the fixture's state environment. Substitute
the parent's selector for `SID` and the child's for `CHILD`.

```bash
go run ./cmd/evener doctor tree "$SID"
go run ./cmd/evener doctor jobs "$SID" --json
go run ./cmd/evener doctor jobs "$CHILD" --json
go run ./cmd/evener doctor transcript "$SID" --range last:30 --json --full-text
go run ./cmd/evener doctor transcript "$CHILD" --range last:30 --json --full-text
```

Inspect the full results in `tool_results[].content_preview`. Widen
the range if the calls fall outside it. Keep these private.

Match `job_id` and `owner_session_id` in both job reports. The owner must
be the child. Check the parent's `delegates` for the `delegate_id`
whose `child_session_id` matches. Doctor omits `parent_delegate_id`
from the shell rows. To verify that link, set `JOB` to the shell ID
and inspect the parent's forwarded start event with `jq`.

```bash
journal=$(go run ./cmd/evener doctor jobs "$SID" --json | jq -er '.jobs_path')
jq --arg job "$JOB" '
  select(.kind == "job_started" and .job_id == $job) |
  {owner_session_id, parent_delegate_id, parent_job_id}
' "$journal"
```

`parent_delegate_id` should match the delegate. The shell has no shell
parent, so `parent_job_id` should be empty or absent (`jq` prints
`null` for a missing field). See `agent/jobs.go#jobManager.bindDelegateParent`.

The parent can discover a forwarded record even if a separate
[output read](../../docs/internals/job-control.md#reading-job-output)
would fail because the owner's file is gone.

## Cleanup

Confirm that the shell has stopped. If the scenario ended early, stop
only the fixture job. Shut down the disposable session before removing
its working directory.

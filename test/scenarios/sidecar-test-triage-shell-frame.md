# sidecar-test-triage-shell-frame — diagnose a failed test from a watch frame

An observer can triage a short failure from the parent's foreground shell
result. The `assistant.tool` event arrives when the tool returns. Watching a
parent's session events and subscribing to a parent's job output have
different permission checks.

## Pre-state

Use [an isolated hub](../../docs/developing-evener/agentic-testing.md)
with a fresh Evener session, the default `communicate` tool, direct tool
access, and permission to delegate. Select the model for this pass.
Use a new temporary working directory.

## Steps

Give the parent this task.

> 1. Call `delegate` with `watch_parent: true` and the following `prompt`.
>    “You are TEST_TRIAGER. Call `job_watch` with `operation: "create"`,
>    `source: "parent"`, `events: ["assistant.tool"]`, and
>    `event_filter: {"tool_name":"shell"}`. Once it succeeds, report
>    `TRIAGE_READY` with the watch ID using `communicate` with
>    `next: "send_and_end_turn"`. When a watch frame arrives, read
>    `watch_id` and the event's `call_id` and `output`. If the output contains
>    `TEST_FAIL_SIGNATURE`, clear your watch by ID and report
>    `TRIAGE_NOTE watch=<watch_id> call=<call_id> failing=TestFoo diagnosis=assertion-mismatch`
>    with `next: "send_and_end_turn"`. Report `TRIAGE_IGNORED` for any
>    other shell frame. Use no other tools.”
> 2. Wait for the delegate's readiness report. Use a quiet yield if
>    needed. Run exactly one `shell` call in `foreground` mode with
>    `printf 'TEST_FAIL_SIGNATURE TestFoo expected=1 got=0\n'`.
> 3. After the delegate sends its diagnosis, report
>    `SCENARIO_DONE test-triage`. If setup fails, report the failure.

## Expected

- The observer installs the watch before reporting readiness. Starting a
  delegate returns a handle. That handle alone says nothing about whether
  the watch is active.
- A single matching frame names `assistant.tool`, `shell`, and status `ok`.
  The fixture prints failure text and exits successfully. Check `output`
  for the signature. The command in `arguments_json` contains the same
  words even if it never produces them.
- The diagnosis identifies the watch and shell call. The parent receives the
  observer's report through `<delegate-notification>`. The observer clears
  the watch, never reads a job, and neither edits files nor runs tests.

## Doctor audit

Set `SID` and `OBSERVER_REF` to the parent and child selectors in the
fixture. Use its state environment.

```bash
go run ./cmd/evener doctor watches "$SID"
go run ./cmd/evener doctor tree "$SID" --observers
go run ./cmd/evener doctor transcript "$SID" --range last:30 --json --full-text
go run ./cmd/evener doctor transcript "$OBSERVER_REF" --range last:30 --json --full-text
```

Widen the range if the setup or frame falls outside it. Keep the full
text private. Match the receiver's frame to the report. Look up the
delivery ID under the watch in the parent's `doctor watches` output.
Stable delivery strips `delivery_id` lines before the observer sees
the frame. Use the delegate edge to find the child. An observer link
in old metadata cannot establish delivery.

## Sharp edges

- `agent/internal/supervision/watch/frame.go#writeAssistantToolWatchEvent` limits each output or
  error excerpt to 1,000 runes including any truncation marker. Keep the
  fixture short. A background call may return only a handle.
- With an exact local shell ref, the observer can use `read_transcript`
  to read retained output even without a watch. This exercise deliberately
  uses the frame alone. A `job.notification` frame names a shell job and
  its output size. It grants no additional access.
- A separate `job_watch` with `output_match` on the parent's shell job
  must not install. `agent/jobs_nested.go#resolveDescendantJobOwner`
  walks down the live tree. A parent session watch leaves that boundary
  intact.

## Cleanup

Confirm the watch has ended. Clear it by ID if the scenario stopped early.
Shut down the disposable session before removing its working directory.

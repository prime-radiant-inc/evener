# Runbook: error-loop

Did the session repeat an operation without making progress?

## HEALTHY

Neither check fires. The longest identical run has fewer than three
calls or lacks an error result for at least one call. The transcript
also contains no `loop-detected` steering turns.

## INSPECT

Call `doctor_evener` with `command: "transcript"`, the target
`selector`, and `health: true`. To reproduce the check in a shell,
set `ref` to that selector and run

```sh
evener doctor transcript "$ref" --health --json
```

## CLASSIFY

```yaml
audit:
  - title: "Long identical-error tool-call run"
    severity: medium
    category: error_loop
    all:
      - metric: longest_identical_run.errors
        op: "=="
        value: true
      - metric: longest_identical_run.length
        op: ">="
        value: 3
  - title: "Runtime loop-detector fired"
    severity: medium
    category: error_loop
    metric: steering.loop-detected
    op: ">="
    value: 1
```

- Check `longest_identical_run.tool`, `length`, and `all_errors`. Read
  the surrounding turns with `transcript` and a narrow `range`. Verify
  that the operation kept failing. Look for backoff or a changed plan.
- Check `steering["loop-detected"]` separately. Read the response to
  each warning. A warning alone cannot show whether the session adapted.
- If neither check fired but the task stalled, use `transcript` with
  `count` set to the suspected tool, then inspect requests and results.
  Report gaps in the evidence.

## Why the two checks can disagree

Doctor compares consecutive recorded requests by resolved name and a
hash of the sent arguments. A change to `intent` alone can break a run.
A successful reply breaks the sequence when its tool state marks it
quiet. A quiet flag in the result text alone won't break it. Ties favor the
earliest longest run, so a later run of failures can go unseen. Missing
results and failures described only in successful output do not set
`all_errors`.

The live detector, when enabled, normalizes top-level JSON key order
and drops top-level `intent` and `description` from object arguments.
It looks for cycles of one, two, or three calls that fill the configured
window. Repetition can trigger a warning even when every call succeeds.
Both checks can fire for the same incident.

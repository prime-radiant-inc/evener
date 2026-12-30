# Runbook: run-timeout-waste

Did the same work repeatedly time out without a change of plan?

## HEALTHY

Fewer than five terminal jobs have reason `run_timeout`. A slower
build can hit the limit once without a retry problem.

## INSPECT

Call `doctor_evener` with `command: "transcript"`, the target
`selector`, and `health: true`. To reproduce the check in a shell,
set `ref` to that selector and run

```sh
evener doctor transcript "$ref" --health --json
```

Call `jobs` with the same selector for the individual records.

## CLASSIFY

```yaml
audit:
  - title: "Run-timeout jobs wasting budget"
    severity: high
    category: timeout
    metric: jobs.run_timeout
    op: ">="
    value: 5
```

- Compare `jobs.by_terminal_reason.run_timeout` in the health report
  with the `jobs` rows whose `reason` is `run_timeout`. Compare each
  job's `command`, timestamps, and `output_bytes`. Check `diagnostics`
  before relying on an incomplete journal.
- Check whether the agent repeated the same command with the same
  limit. Five distinct slow tasks can trigger the same threshold.
  Look for an attempt to narrow the work or adjust the timeout.
- Use the job rows to count timeouts with zero recorded output.
  `jobs.zero_output_terminal` covers every terminal reason. Zero
  bytes alone cannot tell you whether the command printed anything.

# Runbook: stale-notification

Did repeated notifications arrive after the last visible terminal reply?

## HEALTHY

The transcript records fewer than two notification steering turns
after the last qualifying reply, or it contains no such reply.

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
  - title: "Stale notifications after end_turn"
    severity: low
    category: stale_notification
    metric: stale_notifications
    op: ">="
    value: 2
```

- Check `stale_notifications`. Inspect the trailing turns with
  `transcript` and a narrow `range`. Confirm whether the session still
  owed a response or had a job or delegate outstanding. Check `jobs`
  and `tree` with `observers: true` when needed.
- If a watch kept restarting work, check `watches` and follow
  `observer-self-loop`. Report the effect of late delivery separately
  from the count.

## What the count means

Doctor uses the last accepted reply marker or qualifying turn-ending
result-tool call. Doctor skips errors, quiet results, and
requests marked as awaiting an answer in the recorded tool state.
Older result content can count an accepted `send_and_await_answer`
with no `end_turn` as terminal. Without a recorded verdict, Doctor
can infer the boundary from the call arguments and a message.

Only later `STEERING` turns of kind `notification` count. The metric
does not check elapsed time, remaining work, or whether the recipient
acted. `user_corrections` includes those turns too. Neither count
proves that anyone wasted a turn.

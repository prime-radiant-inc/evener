# Runbook: observer self-loop (runaway fuse)

Did a watch react to its own influence until the runtime dropped a send?

## HEALTHY

No watch has a recorded runaway drop. A prior delivery from the same
watch can legitimately influence a later one. Even a nonzero
`max_self_influence_depth` alone cannot establish a runaway.

## INSPECT

Call `doctor_evener` with `command: "watches"` and the target `selector`
to list watches. Repeat with `self_loops: true` to isolate recorded
runaway drops. To reproduce both reads, set `ref` to the same selector.

```sh
evener doctor watches "$ref" --json
evener doctor watches "$ref" --self-loops --json
```

To check related sessions, call `tree` with `observers: true`. Repeat
the watch check for each relevant session. Check for unresolved edges
and `failures` before concluding that the sweep covered every watch.

## CLASSIFY

- Check `jobs` for the same selector. Read `diagnostics` even when
  `watches` reports no failures. A `job_journal_torn_tail` can hide
  the final drop or leave a send apparently pending. Repeat both reads
  once writes stop. If the gap remains, mark coverage incomplete.

- For each watch with `runaway_drops > 0`, report one high-severity
  `watch_runaway` finding. Use `watch_runaway:<sessionID>:<watchID>`
  as the signature and `diagnosis` as the route.
- Record the watch ID, reproduction command, and delivery IDs of rows
  with `terminal: "dropped"` and `diagnostic_reason: "runaway"`.
  Include `max_self_influence_depth` and `runaway_drops` in the
  description. Check who sent and received each notification.
- An empty `watches` array in a complete filtered report means no
  recorded runaway drops. Emit nothing for bounded self-influence.
- Read `watches` without `self_loops` even if the filtered list is
  empty. For registrations without `send_to`, check the transcript of
  the session that owns the watch journal for `watch notification dropped: runaway`.
  This guard can stop a chain without recording a dropped send.
  The usual receiver can be another session. If the registration is
  missing, leave the send target unknown.

## Interpret the depth

The runtime counts distinct prior deliveries across generations for
the fuse. It can combine ancestry when pending updates coalesce.
At depth eight or more it drops the send. A short diagnostic chain
cannot rule this out. Use the saved outcome instead of counting hops.

# Runbook: watch delivery health

Did a watch lose a notification or leave a send pending?

## HEALTHY

Each expected delivery settled or has an explanation. No unresolved
send remains after the session and its outstanding work have finished.
Several pending updates can produce one delivery.

## INSPECT

Call `doctor_evener` with `command: "watches"` and the target `selector`.
To reproduce it, set `ref` to that selector.

```sh
evener doctor watches "$ref" --json
```

Read `failures` first. For each watch check the condition, target,
receiver, and `send_to`. A recorded end notice reports teardown.
Even a delivered end notice cannot prove the condition matched.

## CLASSIFY

- For a watch without a send target, check the receiving session's
  transcript for the notification. Check the session that owns the watch journal
  for a runaway diagnostic. The two sessions can differ.
  `deliveries` lists only settled watch sends. An empty list cannot
  establish a loss. If the evidence is inconclusive, record the
  outcome as unknown.
- Check `jobs` for the same selector. Read `diagnostics` even when
  `watches` reports no failures. A `job_journal_torn_tail` can hide
  the final drop or leave a send apparently pending. Repeat both reads
  once writes stop. If the gap remains, mark coverage incomplete.
- For each row in `deliveries`, check `terminal` and `diagnostic_reason`.
  For a confirmed unexpected drop or eviction, report a medium-severity
  `dropped_delivery` with signature
  `watch-delivery-health:dropped_delivery:<ISO-week>`. Group the
  affected watches and deliveries. Explain why each loss mattered.
- For a runaway drop follow `observer-self-loop`. Report the incident
  once. For an expected termination or superseded update, emit nothing.
- If `still_pending` is positive, recheck after work settles. Verify
  the session has finished and the send cannot progress before reporting
  `stuck_processing` at low severity. Use
  `stuck_processing:<sessionID>:<watchID>` as its signature.
- Route both delivery problems to `diagnosis`. Include the session
  reference, watch IDs, available delivery IDs and the reproduction
  command. If you cannot establish the outcome, describe the missing
  evidence separately.

## Reconcile the counts

`distinct_deliveries` equals `delivered + dropped + evicted`. Settled
`end_notice` rows count separately in `end_notices`, omitted at zero.
`coalesced` compares `pending_lines` with **all** settled rows, including
end notices. A still-pending send can also make this flag true. Check
`still_pending` and each row's `coalesced_count` before attributing a
difference to coalescing. The flag alone warrants no finding.

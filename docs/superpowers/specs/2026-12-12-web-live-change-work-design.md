# Limit browser work on live session changes

One reply chunk should leave other conversations’ queues, questions and tab
titles alone. Keep every Live transcript current, even when no pane is open.
Keep pending delivery, question reconciliation and restored labels working.

## Approaches

Use the reducer’s existing changed refs for the synchronous publication that
produced them. Comparing full snapshots repeats work the reducer has done.
Suspending background subscriptions would sacrifice fresh opens.

Queue and question listeners use the exact previous and next maps to recognize
that publication. Other writes still reconcile from snapshots. Question body
arrivals reconcile just their own ref. Dock titles observe open panes’ names,
with loaded navigation as a fallback.

Reuse immutable outlines and byte counts across body eviction. Command rows
share the last delegate fingerprint for the same thread snapshot and summary
suffix. Working rings share one eight-step clock. Preserve storage rules,
motion duration and reduced motion. Verify work counts separately from
browser CPU measurements.

# Locate stalled history reads

**Approved scope:** Extend the existing 30-second warning. Keep the 16-slot
limit, the wait for the next slot, and request ordering unchanged.

## Why

The [dispatcher](../../../internal/appserver/dispatch.go) can report 16 reads
in `hub`, zero resolved relay owners and an oldest slot age of 162 seconds.
The [relay read](../../../cmd/evener-hub/app_relay_read.go) marks `hub` on
return, even on error. Both recovery from a failed local lookup and starting
a remote subscription can therefore look the same. The slot age alone says
nothing about when the current step began.

## Approaches

Jesse chose one aggregate snapshot when the existing warning fires. Per-read
logs add traffic to healthy requests. A live profiler could show deeper stacks
but would require a separate capture during a stall.

## Evidence to collect

Keep the existing counts, outbound depth and oldest slot age. For each active
phase, report its count and the longest continuous time any read has spent
there. Distinguish roster refresh, saved fallback, starting a subscription and
waiting for another read to establish it. Leave other hub work labeled `hub`.

Count distinct requested session addresses separately from resolved relay
roots. Repeated reads of one address count once. Two sources can use the same
thread ID. Skip unknown targets. Only the counts leave the process.

No request IDs, session refs or message content in logs. No extra timers,
per-read logging, profiling or live deployment. This snapshot identifies
where reads are now. It cannot reconstruct completed phases or explain an
earlier stall.

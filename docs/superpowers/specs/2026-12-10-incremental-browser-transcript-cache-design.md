# Browser transcript cache

The cache makes a second visit faster. The hub owns recorded history. A streaming reply must not wake IndexedDB; recording one changed item must not read or rewrite its neighbors. With 100 items and 100 turns, the previous header-only path issued 200 history deletes and 200 puts.

## Content

Keep unfinished replies and running tools in memory. A cold offline open can show confirmed history, stable tool descriptions and durable notices. Store one full copy of each confirmed chat message. Messages up to 16 KiB fit in the outline. For longer messages, keep the wire preview (up to 512 bytes) in the outline and the received full text separately. Reopening a session need not read offscreen full text. A later preview cannot downgrade matching complete text. Show a tool call and its result together; cache full tool detail only when a reader requests it.

## Writes and reclamation

Publish live data immediately. Commit confirmed changes in batches by changed key. Keep scope, incarnation, version, position, missing-range and Clear/delete checks. An uncertain cache is a miss; a miss must not block a healthy session. Reset only reconstructible browser transcript content on schema change, leaving unrelated storage and deletion fences alone.

Use a 512 MiB soft disk target per origin. An infrequent idle check after growth examines session metadata. Coarse user-open recency is sufficient; background updates and reading bodies need no recency write. Drop optional data from cold sessions in bounded transactions, by key range, without loading payloads. Retain conversation text and tool intents until genuine space pressure calls for dropping the oldest whole sessions. Do not expire them just because a date passed. Quota denial can request early cleanup; persistent denial suspends optional writes without stalling live use.

## Opening

Start the hub request without waiting for disk or unrelated writes. A local preview can win first paint. A late cache result cannot displace newer history, cross a deletion, or claim coverage the client does not hold. Offline, show the available pages without implying a partial window is complete.

Keep previously loaded older pages on disk when a bounded hub response confirms the same history. An explicit replacement or a different history discards them. A terminal history error leaves the readable preview in place and ends the retry; a later reconnect can refresh it.

```mermaid
flowchart LR
  Stream[Unfinished reply] --> RAM[Memory]
  Chat[Recorded chat and intent] --> Durable[Changed records]
  Raw[Tool detail] -->|Demand| Optional[Optional cache]
  Idle[Idle after growth] -->|Soft pressure| Optional
```

## Acceptance

Check real IndexedDB operations at 10 and 100 rows: no disk accesses for streamed text, no rewrite or enumeration of unaffected rows on a delta or a body read. Check duplicate, replaced, evicted, missing and stale records, reopen with pending disk writes, delayed cache hits versus fresh hub data, actual quota denial, and fence-preserving reset. Re-profile on Safari after deployment before attributing a CPU or typing-latency change to this work.

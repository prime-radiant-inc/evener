# Incremental browser transcript cache

A running session changes continuously. Rendering a partial reply must not wake IndexedDB. Recording one history item must not read, serialize, delete, or rewrite the rest of the session. On `de0f210b6c`, changing just the live reply in a cache with 100 items and 100 turns caused 200 history deletes, 200 history puts, and a read of every cached message body.

## What survives a reload

The open pane shows every live update. A cold, offline open shows recorded history, the saved header, and durable notices. Streaming text, previews, and running tool state come from the live session. Filter at the point that builds the durable header so an unrelated write cannot save a partial reply. Keep publication ahead of persistence and use the existing server read to recover a missing cache.

## What a write touches

- With headroom and no archives due for expiry, a header-only change touches no item, turn, or body rows. A delta or prepend reads the existing rows at incoming keys and writes only winning changes. Reapplying an equal or older version does no history writes; a real row still upgrades an equal-version identity-only placeholder.
- The shared planner returns row updates rather than a merged snapshot. Only an authoritative replacement may discard the old outline. Preserve the oldest-position cut, source ordering, alias lookup, Clear epoch, deletion generations, and same-incarnation bodies. Memory and SQLite apply the same write decisions; only the web port needs a new disk layout.
- Store an additive byte charge for the outline in session metadata. Adjust body bytes once per distinct changed key, using the winning version and the signed size change. Keep one database-wide byte total in the same read/write transaction as the affected rows. Another tab, an abort, and reopening the DB must all see a consistent total.
- Under budget, the web port checks only that total and an index of archived sessions due to expire. Under byte pressure, use session metadata and indexed body sizes/access times for the existing eviction policy. Choosing victims must not deserialize unrelated message bodies. A pressure pass may enumerate candidate metadata; an ordinary write must not.
- Keep the existing policy: at most the smaller of 256 MiB and 25% of the reported quota, with the 256 MiB budget if no estimate is available. Only archived sessions expire after 30 days. Evict bodies before outlines and protect the active outline. An outline can exceed the budget; optional bodies that still do not fit stay out. This budget measures encoded transcript data, not physical disk usage.

```mermaid
flowchart LR
  U[Session update] --> P[Publish to open panes]
  P -->|Only live output| M[Keep in memory]
  P -->|Recorded changes or durable notices| T[Begin fenced transaction]
  T --> K[Resolve touched keys and byte changes]
  K --> E[Expire due archives and evict if needed]
  E --> C[Commit rows and byte total together]
```

On upgrade, discard reconstructible rows in `evener-session-cache`. Retain the Clear and deletion fences. No migration of transcript content, change to drafts or queued sends, server change, or native cache reset is required.

## Acceptance

Repeat the 10-row and 100-row workloads. At either size a partial reply causes zero cache writes; a recorded one-row delta changes one history row. Inspect real IndexedDB operations via the test factory. Check cold reads, reconnects, authority, and eviction using retained data and versions, not elapsed test time. A Safari profile after deployment is a separate check: operation counts cannot establish the CPU percentage or keystroke latency on Jesse's Mac.

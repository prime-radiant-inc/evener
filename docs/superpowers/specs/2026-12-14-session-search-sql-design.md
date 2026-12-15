# Session search SQL work

Keep incremental search writes from scanning every prompt, and order hits
once. Only the rebuildable mirror changes. Search must still repair missing
rows and replaced files, and never join stale matches to newer metadata.

## Approaches

FTS5 can seek by SQLite rowid, but a session ID predicate scans the virtual
table. Keep the rowids SQLite assigns alongside the committed snapshot.
This needs neither a persistent lookup table nor a collision policy for
hashed session IDs. Carry unchanged rowids across moves and forget them if
publication fails. Count the small, one-row-per-document FTS5 document-size
table instead of reading every virtual row. Keep the owner and sequence
check inside the same immediate transaction.

SQLite's stored ranks can lag after an insert or reorder. Asking SQLite to
sort and then discarding that order costs work without improving the answer.
Use MATCH for membership and walk the current resident order before paging.

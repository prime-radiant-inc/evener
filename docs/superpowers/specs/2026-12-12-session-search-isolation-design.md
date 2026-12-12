# Session-search isolation

Durable hub state stays in the configured `past_index_db`. The rebuildable
session-search FTS mirror is its sibling `<past_index_db>.session-search.db`,
may be deleted and rebuilt, and is distinct from message-search `search.db`.

## Approaches

- Keep every past store in `past_index_db` (rejected: an FTS rebuild can block
  durable archive writes).
- Move every past store to a new file (rejected: relocates durable user data).
- Reuse message-search `search.db` (rejected: separate owner and lifecycle).
- Give only the FTS mirror its own SQLite file (chosen).

## Constraints

- No migration, move, deletion, or new config key; derive from the durable file.
  No timeout change.
- Archive, favorites, pins, seen markers, and identity stay in `past_index_db`;
  settings reports the mirror path and size.

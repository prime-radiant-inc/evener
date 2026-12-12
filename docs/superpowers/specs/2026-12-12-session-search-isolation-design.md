# Session-search storage isolation

## Problem

`cmd/evener-hub/hub_startup.go:417-427` gives the configured `past_index_db` to
both the searchable past-session mirror and the durable archive, favorite,
pin-section, session-seen, and hub-identity stores. A full trigram rebuild in
`cmd/evener-hub/internal/hubcore/past.go:1254-1308,1339-1358` holds an immediate
write transaction on that same file.

On a disposable SQLite WAL copy of the real schema, a full trigram build from
21,278 synthetic 3,000-character prompts exceeded the 5,000 ms busy timeout and
made a concurrent archive upsert return `SQLITE_BUSY` (code 5). The previously
stored decision stayed unchanged, and the upsert succeeded once the rebuild
released the file. The same archive upsert also succeeded while a writer held a
lock on a separate mirror file. No production holder has been identified.

## Approved scope

Only the rebuildable session-search FTS mirror gets its own SQLite file. The
durable archive, favorites, pin sections, session-seen markers, and hub identity
stay in the configured `past_index_db`, at the same path, with their existing
content. No move, migration, deletion, message-search reuse, or timeout change.

## Approaches

1. **Keep one file (today).** Rejected: a rebuildable index can hold the write
   lock long enough to fail durable archive decisions.
2. **Give every past store its own file.** Rejected: relocates durable user
   data and violates the selected `past_index_db` path.
3. **Reuse the message-search `search.db`.** Rejected: that file has a separate
   owner, lifecycle, and schema.
4. **Raise the busy timeout or drop immediate transactions.** Rejected: it
   masks writer contention, has no bounded rebuild duration, and leaves the
   snapshot-upgrade failure mode in place.
5. **Isolate only the FTS mirror.** Chosen: durable decisions stop sharing a
   write lock with derived search data.

## Design

The durable index path stays exactly as resolved today. A reserved
`session-search/` directory beside it holds one mirror per durable filename:
`index.db` becomes `session-search/index.db`, and a custom `past.db` becomes
`session-search/past.db`. Distinct configured durable files in one directory
therefore get distinct, collision-free mirrors, and the mirror follows a custom
`past_index_db` without a new configuration key. The normal message-search
`search.db` remains a separate file in the parent directory.

`hub_startup.go` passes that derived path only to
`hubcore.NewPastIndexWithDB`. `NewArchiveStore`, `NewFavoriteStore`,
`NewPinSectionStore`, `NewSessionSeenStore`, and `NewHubIdentityStore` keep
`r.pastIndexDB`. `PastIndex` already accepts an arbitrary database path and
rebuilds from session metadata, so no storage abstraction or migration is
needed.

An existing hub may already have mirror tables inside `past_index_db`. They are
left untouched, are no longer read, and hold no durable decisions. The mirror is
created empty when absent and rebuilt from session metadata. The message-search
`search.db` is unchanged. Settings continues to describe the session-search
index, so its path and size report the derived mirror; the configured
`past_index_db` stays the durable path.

## Acceptance

- The durable stores keep their schema, contents, and configured path.
- Startup writes the FTS schema to `session-search/<past_index_db base>` and
  leaves `past_index_db` without new FTS tables.
- An immediate writer transaction held on the mirror does not delay or fail an
  archive `Set` or `Decisions` on the durable file.
- A restart rebuilds the mirror independently of the durable decisions.
- No busy timeout, message-search path, or existing durable content changes.
- Settings reports the mirror's path and size, not the durable file's.

## Non-goals

Dropping the old mirror tables from existing durable files, a new configuration
key, a shared abstraction for all past stores, message-search changes, and UI
changes.

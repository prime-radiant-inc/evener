# Session search in the hub

Use [the command palette](../daily-work.md#find-a-conversation-by-what-someone-said)
to find a conversation. To change search, start with
[hubSearch](../../cmd/evener-hub/app_search.go) and the
[AppWire types](../../appwire/types_session.go). For backups and moves,
see [hub state](evener-hub-state.md#inventory-before-copying).

## Query the hub

Send `evener/search` over the authenticated AppWire connection. Go callers
can use `appwire.Client.Search`. The hub combines its roster and indexes.
It sends no search to a session daemon or attached hub. Navigation can
show sessions that the connected hub's roster and indexes do not cover.
The palette has no HTTP fallback.
Keep `thread/list` independent of this search.

```json
{"query":"\"search party\" met","scope":"all","sessionKind":"all"}
```

| Parameter | Meaning |
| --- | --- |
| `query` | An empty or blank query returns eligible live and recent past sessions. The web palette handles empty input locally. |
| `scope` | Defaults to `all`. `live` admits only unarchived live sessions. `archived` admits archived sessions, including live ones. |
| `sessionKind` | `root` selects top-level sessions. `all` includes children throughout. Omitting it excludes children from `live` but allows them in `past` and `inSessions`. |

Invalid filters return an AppWire parameter error. Check the echoed scope
and session kind before relying on a filter. Older hubs can omit them.
The hub uses the navigation archive rules, including project decisions
and inactivity. If it cannot read archive decisions, `live` and `archived`
queries fail. For `all` the hub logs the error and proceeds without those
decisions. Age can still put a session in the archive.

### Read the result

Use the qualified `ref` for navigation and grouping. A session ID alone
loses the source. The browser opens `/s/` followed by the encoded ref.
A session can match both metadata and messages.

| Group | Membership and order |
| --- | --- |
| `live` | All admitted live metadata matches in roster order adjusted for saved activity. No 20-row cap. |
| `past` | Up to 20 ended metadata matches in index order. Filter out live IDs and refs, superseded sessions, and excluded rows before taking the limit. |
| `inSessions` | Up to 20 sessions with matching messages, live first, then ended. Selection follows session order. `hitCount` counts matching messages in the index. `hits` contains up to three, newest first by transcript position. |

Empty `live` and `past` are arrays. The hub can omit `inSessions` when
nothing matches or the index is unavailable. A message lookup failure
costs that group alone. These caps limit the response and the number of
messages whose text the hub fetches for excerpts. A common word can still
match thousands of index rows.

Each result has `id`, `title`, `project` (the working directory's basename),
`state`, `age`, and `ref`. Read `archived` and the pending question, answer,
and approval flags separately from `state`. Live results use normalized
state and `now`. The title falls back from a saved name to the first
prompt line and then a short ID. Past results use `ended`, the age of
the last update, and the saved name or short ID.

For Past and, with `sessionKind: "all"`, the other groups, look for
`isSubagent` and an optional `topLevel`. The hub follows ancestry and
fork continuations. A parent can anchor a child without matching the
query itself. Keep a child visible even if its ancestry fails to resolve.
Group by the returned anchor ref. See
[browser search](../product/browser-data-flows.md#finding-a-session)
for how the palette merges results.

## Distinguish the two indexes

### Session metadata

[PastIndex](../../cmd/evener-hub/internal/hubcore/past.go) keeps a current
ordered snapshot in memory. It mirrors searchable text into
`<past_index_db>.session-search.db`. A separate file keeps rebuilds out
of transactions on the durable hub database and lets the message index
refresh independently. The mirror path follows the configured database
filename. It needs no extra setting.

Live search checks the trimmed query as a case-insensitive substring of
the ID or displayed title. One `MatchIDs` call checks the live IDs against
saved metadata, even for sessions far outside the first page of Past.
Metadata search requires every folded term somewhere in the ID, name,
working directory, or original prompt. Terms can match inside words and
across fields. Path fragments such as `work/repo` stay together.

The FTS5 trigram index can search the full prompt when available. Short
code literals such as `c#` can use a substring predicate on the mirror.
Ordinary short terms, an unavailable mirror, or a stale one that cannot
catch up send the search to memory. There the prompt is only a prefix.
The mirror can also retain just a prefix when a full prompt read fails.
A valid empty mirror result ends the search.

### Messages

[MessageSearch](../../cmd/evener-hub/internal/hubcore/message_search.go)
indexes saved user and agent messages plus steering from users, parents,
and peers in `<hub_state_root>/search.db`. It requires nonblank text,
a transcript key, and a position. It strips the peer envelope. Tool
results, reasoning, and internal nudges stay out of this index.

The hub splits the query into lowercase runs of letters and digits.
It needs at least one word of two or more characters or a quoted span
of at least two words, such as `"I/O"`. Every term must match **one
message**. Unquoted words match word prefixes in any order. Straight
double quotes require consecutive whole words in order. A missing closing
quote extends the phrase to the end. The hub builds the FTS expression
itself, so typing `OR` searches for another word.

A hit gives the item's `transcriptKey`, `position`, and `snippet`. Render
the parts as text and highlight runs with `match` set. The
[excerpt builder](../../cmd/evener-hub/app_search_snippet.go) favors
the first quoted phrase and can extend a cut to keep it whole. The web
palette uses the newest excerpt and opens the session. A local Find
scan may see different text.

## Keep search off the navigation path

At startup the hub loads the resident index first. A background sweep
publishes the metadata mirror after the listener binds. Roster updates
and history reads can advance the snapshot without waiting for search.
After the first publication a search can catch up deferred changes if
the publisher is idle. It can use memory during a rebuild.

- Publish against a snapshot generation. Check it again when joining
  matches to resident rows. SQL determines membership. Walk the current
  resident order once before paging because stored ranks can lag moves.
- Keep the SQLite rowids assigned at insert with the committed snapshot.
  Carry them across reorders. Compare the searchable fields and full
  prompt fingerprint so an edit beyond the prefix counts. Delete changed
  and removed rows by rowid in batches of up to 500. Reinsert changed
  rows and insert new ones. A session ID predicate would scan the
  virtual table.
- Verify the document count in `past_sessions_fts_docsize` and the
  `owner` and `seq` in `past_sessions_fts_state` inside the same immediate
  write transaction as the delta. A missing row or a replaced database
  can invalidate the baseline. Rebuild when it fails validation.
  Roll back failed writes and discard the in-memory baseline and rowids
  after a failed publication.
- Refresh the message index even when session metadata stays unchanged.
  Apply each transcript read in a transaction. Check the session's
  deletion generation so a late read cannot restore a forgotten session.
  Recent messages can lag the open pane.

## Verify a change

Exercise `TestHubRPCSearchRoundTrip` through the Go client. Cover scope,
lineage, missing stores, concurrent publication, replaced files, reordered
rows, and prompt edits past the prefix. In the web tests, script the typed
client, delay a reply across a query change, and check the selected ref
and marked snippet. Regenerate AppWire outputs after changing the catalog
or types.

```sh
go test ./cmd/evener-hub ./cmd/evener-hub/internal/hubcore \
  -run 'Test.*(HubSearch|HubRPCSearch|SearchSnippet|SessionSearch|MessageSearch|FTS|MatchIDs|PastIndex)'
cd cmd/evener-hub/frontend
npx vitest run src/shell/palette
```

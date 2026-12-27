# Troubleshooting: reference

Commands for finding out what a session did, and recovering a lost transcript. [Troubleshooting](https://evener.org/docs/troubleshooting.html) lists symptoms and fixes for people.

A failed or interrupted call does not show that nothing happened. Check the recorded outcome and the files before repeating anything that writes, spends money or changes a remote host.

## Separate a failed read from a lost connection

Preserve the exact error, the session reference, and the host. Reconnect
after a connection failure. For a persistent loading screen or
`transcriptHistoryFailed`, check the session on its host with the
commands below. A failed read leaves the contents unknown.

Keep the AppWire reference for the hub. Start with the bare ID for
Doctor. Match the service's state environment. Doctor ignores the
hub's `state_glob`. For custom storage, pass `--state-dir DIR` with
the actual project directory containing `sessions/`. Verify the
path before treating an empty result as missing history.

For `unsupported transcript format`, check the header's `kind` and
`format_version` privately. Only a version 1 transcript is a candidate
for [offline conversion](https://github.com/prime-radiant-inc/evener/blob/main/cmd/evener-transcript-v2-upgrade/README.md).
Match the header's `session_id` with the filename and saved metadata.
Ask the operator to stop writers and preserve a backup. For one session,
use the exact copied transcript path as `--root`. Choose `--since`
to cover the preserved modification time. Repeat the dry run after
a window change and require one eligible file. Report the dry-run
counts and errors. Get approval for the exact files before applying
as the owner.

Set `bucket` to the copied directory containing `sessions/` and `session`
to the bare ID for a standalone copy. Use `proj:PROJECT:ID` only
when Doctor can discover that project under `evener/projects`.
Verify the path before inspecting the converted copy.

```sh
evener doctor locate "${session:?}" --state-dir "${bucket:?}"
```

Stop if the path differs from the copy. Pass the same `--state-dir`
to every check on the copy. Never test a repair by resuming the session.

## Inspect a saved session

These commands inspect saved state without changing it. Substitute the
`transcript_ref` from `sessions --json` for `SESSION`. If the reference is
empty, use `session_id`.

```sh
evener doctor sessions --json
evener doctor locate SESSION
evener doctor transcript SESSION --format outline
evener doctor transcript SESSION --range last:10
evener doctor jobs SESSION
evener doctor apilog SESSION --summary
```

If an ID matches more than one project, use `proj:PROJECT_ID:SESSION_ID`. `current` is not accepted. Use `sessions --bucket PROJECT_ID` to narrow the listing. Passing a project directory under `evener/projects/` to `--state-dir` still lets doctor search sibling projects. A live process may not have finished writing. The output can contain private content.

| Command | Use |
| --- | --- |
| `evener doctor tree SESSION` | Parent, delegate and observer relationships. `--observers`, `--depth N`. |
| `evener doctor watches SESSION` | Watch deliveries. `--self-loops` selects watches with recorded runaway drops. |
| `evener doctor plugins` | Plugin store health. A temporary file tests write access. |
| `evener doctor schedules` | Scheduled jobs. |
| `evener doctor harnesses` | External harness readiness. |

For Pi in full MCP mode, `evener doctor harnesses` can run `pi --version`
in a temporary directory that Evener removes afterward. It leaves saved
sessions alone. `evener harness check ID` launches a live session in a
disposable directory with the shell's environment
and without the hub's sandbox admission. Run it only when you intend to
start that external software.

Use `evener doctor SUBCOMMAND -h` to check flags. See the [CLI reference](https://evener.org/docs/cli.html) for command scope.

For a missing reply, run `evener doctor mutations SESSION --json`.
For the first input in a local `thread/start`, match `result.turn.id`
to `stable_turn_id` when available. Use only `journal` entries whose
`method` is `turn/start`. The hub assigns the first input its own
mutation ID. For direct turn requests, match
`params.clientMutationId` to `client_mutation_id`. In a browser outbox row,
use `payload.clientMutationId` when nonempty. Otherwise use the row's
`clientMutationId`.

Check `journal` for a receipt or rejection. Match the same
`client_mutation_id` in `input_queue` for queued input and
`pending_executions` for unfinished work. After a stop, check
`queue_held` for paused input and `steering_held` for pending steering.
Without a durable receipt, delivery remains uncertain. Verify the
effect before retrying.

## Provider calls

The transcript does not record provider attempts. The API log does.

```sh
evener doctor apilog SESSION --summary    # attempts, tokens, latency
evener doctor apilog SESSION --errors     # failures by class
evener doctor apilog SESSION --empty      # empty responses
evener doctor apilog SESSION --cache-spikes --threshold 50000
evener doctor apilog SESSION --health     # one-line verdict
evener doctor apilog SESSION --validate   # whole-history integrity
```

Logging defaults to off. An empty or missing log says nothing about
whether the provider received a request. Only record a reproduction
with the user's approval. Enable `api_log` for that launch or use
`--api-log on` for a one-shot run. Logs can contain private prompts and
responses. Protect delegate logs and `unattributed.api.jsonl` too.

Row filters leave totals for the whole log intact. In JSON, check
`matching_calls`, `calls_truncated`, and `settlements.truncated`. Doctor
keeps the last 100 matching attempts and the last 100 settlements
independently. Group retries by `attempt_group_id`. A group can also
represent a model listing. `--cache-spikes` uses uncached input tokens.
Subtracting cache reads again would undercount.

An interrupted stream leaves the provider's outcome uncertain.
`--validate --json` can report `clean: true` with a `partial_tail`.
If that fragment matters, preserve a private copy before resuming.
Opening the log for session ownership can truncate an incomplete tail.

## Reconstruct a lost transcript

`evener doctor reconstruct` applies only when an external AgentsView `sessions.db` archive holds the missing conversation and the root session's `.meta.json` still exists. The hub's `index.db` is not that archive. If the original transcript exists, use a backup instead. Forked or delegated histories and mismatched metadata are refused.

Work on private copies of the database and the metadata file, and keep the originals and their checksums. Copy the database with SQLite's backup operation or with its writer stopped; copying the main file while it is live can lose WAL contents. The output directory must not exist yet and should be outside the live state root.

```sh
evener doctor reconstruct "$session" \
  --agentsview-db "$archive_copy" --meta "$meta_copy" \
  --output-dir "$staging" --json
```

Add `--mutations "$mutations_copy"` if the matching mutation journal survives. It recovers input identities, not a runnable queue. On a nonzero exit, preserve the inputs and check the reported failure before trying a fresh staging directory.

Then read `report.json` in the staging folder. Compare `recovered_through` with `metadata_updated_at`, since the metadata may describe later work the archive lacks. Review `missing_tool_outputs`, `historical_attention_records` and `limitations`. Check `transcript_sha256` and `source_snapshot_sha256` (the second is of the normalized `source-snapshot.json`), and recheck the original hashes.

```sh
evener doctor sessions --state-dir "$staging" --json
evener doctor transcript "$session" --state-dir "$staging" --format outline
evener doctor transcript "$session" --state-dir "$staging" --range last:10
```

The result is readable history only. It does not recover jobs, delegates, task lists, queues, processes, pending notices, media or provider replay data, and it is not safe to assume the session can resume. A missing tool output says nothing about whether the tool succeeded. Do not install the staged files over live state.

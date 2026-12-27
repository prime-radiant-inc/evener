# Troubleshooting: reference

Commands for finding out what a session did, and recovering a lost transcript. [Troubleshooting](https://evener.org/docs/troubleshooting.html) lists symptoms and fixes for people.

A failed or interrupted call does not show that nothing happened. Check the recorded outcome and the files before repeating anything that writes, spends money or changes a remote host.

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
to `stable_turn_id` when available. The hub assigns the first turn a
separate mutation ID. For direct turn requests, match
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

Logging is off by default, so the log may be empty or missing. It has to be on before reproducing: the hub's `api_log` setting, or `--api-log on` for a one-shot run. It records full request and response bodies, so turning it on is the user's decision. An attempt record shows what Evener observed; after an interrupted stream the provider's side is unknown.

Row filters leave whole-session totals intact. Check `matching_calls` and
`calls_truncated` in JSON. The report keeps the last 100 matches.
`--cache-spikes` compares the threshold with the recorded uncached input.
Subtracting cache reads again would undercount. A retry group contains
several attempts, so count distinct groups when investigating repeated work.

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

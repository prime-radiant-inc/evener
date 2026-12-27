# Troubleshooting: reference

Commands for finding out what a session did, and recovering a lost transcript. [Troubleshooting](https://evener.org/docs/troubleshooting.html) lists symptoms and fixes for people.

A failed or interrupted call does not show that nothing happened. Check the recorded outcome and the files before repeating anything that writes, spends money or changes a remote host.

## Inspect a saved session

`evener doctor` reads saved files and changes nothing. Get an ID or full ref from `sessions` and use it in place of `SESSION`.

```sh
evener doctor sessions --json
evener doctor locate SESSION
evener doctor transcript SESSION --format outline
evener doctor transcript SESSION --range last:10
evener doctor jobs SESSION
evener doctor apilog SESSION --summary
```

If an ID matches more than one project, use `proj:PROJECT_ID:SESSION_ID`. `current` is not accepted. `--state-dir DIR` reads a specific project folder. A live process may not have finished writing. The output can contain private content.

| Command | Use |
| --- | --- |
| `evener doctor tree SESSION` | Parent, delegate and observer relationships. `--observers`, `--depth N`. |
| `evener doctor watches SESSION` | Watch deliveries. `--self-loops` shows watches stopped for looping. |
| `evener doctor plugins` | Plugin store health. |
| `evener doctor schedules` | Scheduled jobs. |
| `evener doctor harnesses`, `evener harness check ID` | External harness readiness. |

Every subcommand and flag: https://evener.org/docs/cli.html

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

Logging is off by default, so the log may be empty. It has to be on before reproducing: the hub's `api_log` setting, or `--api-log on` for a one-shot run. It records full request and response bodies, so turning it on is the user's decision. An attempt record shows what Evener observed; after an interrupted stream the provider's side is unknown.

## Reconstruct a lost transcript

`evener doctor reconstruct` applies only when an external AgentsView `sessions.db` archive holds the missing conversation and the root session's `.meta.json` still exists. The hub's `index.db` is not that archive. If the original transcript exists, use a backup instead. Forked or delegated histories and mismatched metadata are refused.

Work on private copies of the database and the metadata file, and keep the originals and their checksums. Copy the database with SQLite's backup operation or with its writer stopped; copying the main file while it is live can lose WAL contents. The output directory must not exist yet and should be outside the live state root.

```sh
evener doctor reconstruct "$session" \
  --agentsview-db "$archive_copy" --meta "$meta_copy" \
  --output-dir "$staging" --json
```

Add `--mutations "$mutations_copy"` if the matching mutation journal survives. It recovers input identities, not a runnable queue. A nonzero exit means the archive was refused: keep the inputs and find out why rather than editing them.

Then read `report.json` in the staging folder. Compare `recovered_through` with `metadata_updated_at`, since the metadata may describe later work the archive lacks. Review `missing_tool_outputs`, `historical_attention_records` and `limitations`. Check `transcript_sha256` and `source_snapshot_sha256` (the second is of the normalized `source-snapshot.json`), and recheck the original hashes.

```sh
evener doctor sessions --state-dir "$staging" --json
evener doctor transcript "$session" --state-dir "$staging" --format outline
evener doctor transcript "$session" --state-dir "$staging" --range last:10
```

The result is readable history only. It does not recover jobs, delegates, task lists, queues, processes, pending notices, media or provider replay data, and it is not safe to assume the session can resume. A missing tool output says nothing about whether the tool succeeded. Do not install the staged files over live state.

## Recover local shell output

If you have `read_transcript`, copy the full `job:job_…` reference
from a shell notice or prefix the job ID with `job:`. Never guess a
suffix. Read only jobs within the user's task. A reference can reach
another project's logs in the same local state home.

1. Pass `transcript_ref` alone for the command, status, and a bounded
   view. Check the output block. A word in the command can look like a
   match even if the command printed nothing.
2. To find a failure, add `output_match: "FAIL"` and `context_lines: 2`.
   Follow `continuation.offset_bytes` with the same search until
   `search_complete` is true. Save any remaining offset for when
   more output arrives or the job ends. Check for skipped lines.
   A positive `retained_start_bytes` means earlier bytes are gone.
3. For raw pages omit the search fields and start `offset_bytes` at
   the first retained byte. Follow the continuation and decode each
   page using `page.encoding`. Report gaps before proposing a rerun.

A snapshot never waits for completion. Use the owner's notification.
The ability to read another session's output confers no right to stop
its job. For a delegate's conversation use its session `transcript_ref`.

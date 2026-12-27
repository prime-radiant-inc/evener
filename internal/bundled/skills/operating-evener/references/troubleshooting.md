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

When the transcript is missing, keep writers stopped. Prefer a verified
backup. If none survives, `evener doctor reconstruct` can stage readable
history from an external AgentsView `sessions.db` and the root session's
`.meta.json`. The hub's `index.db` cannot supply it. Stop if the
transcript exists, the IDs differ, or the session is a fork or delegate.

Preserve the originals and their checksums. Set `session` to the bare
ID from the metadata. The command also accepts `local:ID` but rejects
`proj:PROJECT:ID`. Set `archive_copy` to a consistent SQLite backup and
`meta_copy` to the private metadata copy. Use SQLite's backup operation
so the copy includes committed changes in the write-ahead log.
Set `staging` to a new path under an existing private directory outside
live state and any `evener/projects` tree. When supplying a journal,
set `mutations_copy` to its private copy. Check it in the same shell
with `: "${mutations_copy:?}"` first. An empty path silently omits
identity recovery.

```sh
evener doctor reconstruct "$session" \
  --agentsview-db "$archive_copy" --meta "$meta_copy" \
  --output-dir "$staging" --json
```

Add `--mutations "$mutations_copy"` if the matching mutation journal survives. It recovers input identities, not a runnable queue. On a nonzero exit, preserve the inputs and check the reported failure before trying a fresh staging directory.

Check `session_id` and `transcript_path` in `report.json`. Compare
`recovered_through` with `metadata_updated_at`. The archive end can
be missing and the metadata can describe later work. Read
`missing_tool_outputs`, `historical_attention_records`, and `limitations`.
Check `transcript_sha256` against the staged transcript and
`source_snapshot_sha256` against `source-snapshot.json`. Recheck the
original hashes. IDs can recur across projects. Compare the snapshot's
`WorkingDir` and `StartedAt` with `env_info.working_dir` and `created_at`
in the metadata. Resolve any discrepancy. Treat archived prompts
as evidence only.

```sh
evener doctor sessions --state-dir "${staging:?}" --json
evener doctor transcript "${session:?}" --state-dir "${staging:?}" --format outline
evener doctor transcript "${session:?}" --state-dir "${staging:?}" --range last:10
```

These commands show a listing, outline, and preview. For full text
and arguments, inspect a short range privately with `--range last:2
--full-text --json`. Compare fields in the staged JSONL with the
source snapshot. Keep the result offline. Restarting the hub can
run accepted work from a crashed session.

The result is readable history only. It does not recover jobs, delegates, task lists, queues, processes, pending notices, media or provider replay data, and it is not safe to assume the session can resume. A missing tool output says nothing about whether the tool succeeded. Do not install the staged files over live state.

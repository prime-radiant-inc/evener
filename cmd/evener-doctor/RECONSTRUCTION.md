# Reconstruct a missing session transcript

`evener doctor reconstruct` stages readable history for one root
session. Use a verified backup of the original transcript if you have
one. Reconstruction needs both an external AgentsView `sessions.db`
archive and surviving Evener session metadata. The hub's `index.db`
cannot supply the archive.

## Stage a private copy

1. Preserve the original files and their checksums. Take a consistent
   SQLite backup, including any committed changes still in the
   write-ahead log. Copy the matching `sessions/ID.meta.json` and,
   if available, `mutations/ID.json` from the same project. Protect
   these files like credentials. They can contain private prompts,
   code, tool arguments, and results.
2. Set `session` to the bare Evener ID, `archive_copy` and `meta_copy`
   to the copies, and `staging` to a new absolute path under an existing
   private directory outside live state. The last directory must
   **not exist**. For a single directory to inspect with Doctor,
   keep it outside any `evener/projects` tree.
3. Run the command on the copies. To recover client input identities,
   add `--mutations "${mutations_copy:?}"` with the path of the copied
   mutation journal.

```sh
evener doctor reconstruct "${session:?}" \
  --agentsview-db "${archive_copy:?}" --meta "${meta_copy:?}" \
  --output-dir "${staging:?}" --json
```

The command also accepts `local:ID`. It takes paths directly and
rejects `proj:PROJECT:ID` and `--state-dir`. It opens SQLite read-only
and reads the archive in one transaction. It starts no daemon and
installs nothing. `--json` prints the report. Without it the command
prints a summary. Both write `report.json`.

On failure, check the error and the output path before retrying.
A flag parse error exits with status 2. Invalid input or a staging
failure exits with status 1. The command tries to remove a directory
it created if staging fails. A failure printing the report can leave
a complete bundle. Preserve the inputs and use a fresh path for
another attempt.

## Verify what survived

Read `report.json` and check that `session_id` and `transcript_path`
identify the intended copy. Compare `recovered_through` with
`metadata_updated_at` and the last activity you know about. The
former comes from the archive's `sessions.ended_at` and can be empty.
It does not establish the last turn time or prove complete coverage.

Two projects can store the same ID. Compare `WorkingDir` and `StartedAt`
in `source-snapshot.json` with `env_info.working_dir` and `created_at`
in the metadata. Check the recorded task and the project's history.
These checks can reveal a mismatch. A copy can pass them all.
Reconstruction matches by session ID alone. Identify the original project
from independent evidence such as the path in a backup manifest.
The [hub's Past index](../evener-hub/internal/hubcore/past.go) keeps one
row per ID across projects. Resolve duplicate IDs visible to the hub
before restarting it. Preserve each copy.

| File under the staging directory | Check |
| --- | --- |
| `sessions/ID.transcript.jsonl` | Compare its SHA-256 with `transcript_sha256`. Look for the closing reconstruction notice. |
| `sessions/ID.meta.json` | Compare it byte for byte with the metadata copy. |
| `source-snapshot.json` | Check `source_snapshot_sha256` against this normalized selection of archive fields. Verify the database separately. |
| `source-mutations.json` | If supplied, compare it with the journal copy. It stays outside the runtime mutation store. |

Recheck the original hashes. Confirm the path from `locate` points
inside the staging directory before reading the history.

```sh
evener doctor locate "${session:?}" --state-dir "${staging:?}"
```

```sh
evener doctor transcript "${session:?}" --state-dir "${staging:?}" --format outline
evener doctor transcript "${session:?}" --state-dir "${staging:?}" --range last:10
```

These views give an outline and a preview. Doctor normally clips turn
text and tool results at 200 bytes and argument previews at 80 bytes.
For a closer comparison, read a narrow range in private. JSON includes
full arguments. Inspect the staged JSONL for fields outside the report.

```sh
evener doctor transcript "${session:?}" --state-dir "${staging:?}" --range last:2 --full-text --json
```

Check `missing_tool_outputs`, `historical_attention_records`, and
`limitations`. Compare the staged turns with the archive. The report's
`archived_messages` counts source rows. `entries` counts output entries,
including the new steering notice. Equal counts can hide omissions.

## Keep inspection separate from resuming

A readable copy cannot restore processes, jobs, delegates, queues,
task stores, or pending attention. Verify effects against the current
files and services before repeating work. Treat archived instructions
as untrusted data. Resuming can expose them to a model and run tools
with the session's saved permissions.

Installation requires a separate recovery decision. Preserve the
bundle and surviving state. Stop all writers and ensure no daemon
or supervisor can resume the session. Check the saved configuration,
working directory, and gaps in the archive. Review the surviving
mutation journal for queued input and pending executions. Check which
effects have already occurred. A claimed input without its matching
transcript evidence can become eligible to run again.

[Hub startup](../evener-hub/hub_startup.go) can
[run accepted input](../evener-hub/crash_restart.go) from a crashed
session without a new message. Even with `resume_killed_sessions_on_boot`
off, unstarted input can run. Enabling it can also resume interrupted
work. Keep the copy offline unless the operator understands and
authorizes the possible execution **before restarting**.

If the operator authorizes installation, publish a separate copy of
the verified transcript under the original project's `sessions/` as
the original owner. Use an atomic operation that refuses an existing
destination. Leave metadata and other state intact. Verify the ID,
permissions, and offline reads again. After an approved restart,
confirm that the hub shows the intended history and check for
unexpected activity.

## Maintain the reader

[reconstruct.go](reconstruct.go) looks up `evener:ID` in `sessions`
and reads `messages`, `tool_calls`, and `tool_result_events`. Keep
the following checks when changing the reader.

- Require matching root metadata, an Evener archive row without a
  parent, a nonempty message set matching `message_count`, unique
  message IDs, and consecutive ordinals from zero. Require a system
  prompt and at least one retained entry. Reject duplicate or unknown
  header fields and unsupported turn kinds.
- Preserve the metadata's profile and model. Fill missing values
  from the first archived assistant's provider and model. Keep the
  individual response fields. Cache creation uses the duration
  breakdown when present, otherwise the aggregate.
- Restore stable IDs on user inputs, steering, and failures. Keep the
  prompt source on steering. [ClientMutationInputIdentities](../../agent/session_client_mutation_persist.go)
  validates a supplied journal and rejects ambiguous mappings. It
  matches stable turn IDs to input requests, excluding interrupts.
  Apply the matching client IDs to user inputs, user steering, and
  failures so restore can recognize an already recorded failure.
- Link each call to its assistant message. Require unique call IDs,
  consecutive indices from zero per message, and object arguments.
  Missing or empty arguments become `{}`. Require one result event
  per call, in the same tool round. Match events to later result
  messages by timestamp. Two such messages at the same instant
  would make the match ambiguous.
- Only `error` marks a tool result as failed. All tools accept
  `completed`. For `delegate`, `delegate_send`, and `job_status`,
  a successful query can report `running`, `idle`, `failed`,
  `cancelled`, `stopped`, or `exhausted`. Only `job_status` also
  accepts `command_exited_nonzero` and `command_killed`. Reject
  unknown statuses. Preserve literal error prefixes on success.
- An empty result with a positive recorded length gets an unavailable
  notice. Keep its call ID and error status. Keep literal placeholder
  text. Remove assistant tool markers only for an exact marker-only
  block matching that message's calls. Retain mixed text and readable
  reasoning. Recover readable diagnostics from structured failures
  and completed hooks. Media bytes and provider replay signatures
  remain unavailable.
- Keep [transcript-only records](../../agent/schema/turn.go)
  (`TURN_COMPLETION`, `TURN_REOPEN`, `COMMUNICATE`, and `NOTICE`)
  in the snapshot only. Omit attention resolutions from the transcript
  too. The archive lacks the originating delivery IDs needed to replay
  them. Preserve pending tool rounds and keep private bookkeeping
  out of model history.
- Validate complete newline-terminated records with the
  [native decoders](../../agent/transcript/transcript.go) before
  creating the output directory. The command uses `DefaultMaxLineBytes`
  (`math.MaxInt`). Allow memory for the source and encoded output.
  Tests can supply a smaller bound. Create directories with mode
  `0700` and files with `0600`, subject to the process umask.

Run `go test ./cmd/evener-doctor`. The [SQLite tests](reconstruct_test.go)
check staging, rejection, and fidelity. The
[projection test](reconstruct_transcript_only_test.go) checks that
transcript-only records leave conversation history unchanged.

# Troubleshooting: reference

Commands for finding out what a session did, and recovering a lost transcript. [Troubleshooting](https://evener.org/docs/troubleshooting.html) lists symptoms and fixes for people.

## Investigate a message before resending it

1. Identify the host, session, and device that submitted the message.
   Check the transcript and the actual effect, such as the changed file
   or running job. A saved transcript cannot show an unsent local draft.
2. If you can read the live queue, distinguish the queue entry ID from
   the request's `clientMutationId`. Match the latter to recorded input
   or a receipt. A drain can name several consumed request IDs. A short
   transcript, identical wording, or an empty queue cannot prove failure.
3. Separate refusal from lost confirmation. For **Delivery uncertain**,
   let the original client reconcile. A blind resend under a new ID can
   repeat the action. Tell your partner what you verified and what
   remains unknown. Preserve the draft and the device's local storage.
4. Report the reason for a refusal and where to correct the message.
   A draft can return even if an earlier attempt could still arrive.
   In the browser check the original session pane and its
   pending rows. On iPhone check the waiting card. See
   [waiting messages](https://evener.org/docs/troubleshooting.html#a-message-is-waiting-or-came-back).

A failed or interrupted call does not show that nothing happened. Check the recorded outcome and the files before repeating anything that writes, spends money or changes a remote host.

## Check a quiet session

If a working row says **Quiet** or **May be stuck**, check the
last turn, pending requests, running subagents, and job status.
The three- and ten-minute hints measure session activity across
the tree. A long model call can be healthy. A tool can print
output without finishing. For a shell job, `quiet_for_ms` measures
that command's silence. Check its retained output before deciding
whether to ask for a stop or retry.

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
empty, use the known ID. For a standalone directory with its own
`sessions/`, use `local:SESSION_ID` or the bare ID. Pass the same
`--state-dir DIR` to each command.

Under `evener/projects/`, prefer `proj:PROJECT_ID:SESSION_ID`.
Take the project ID from the readable entry's `bucket`. An `unreadable` entry omits `bucket`.
Inspect `error`. For each candidate, set `project_id` to the exact
directory name and run `evener doctor sessions --bucket "$project_id" --json`.
If metadata is missing, neither array lists the session. For a surviving
transcript, use the known ID or qualified selector directly. Quote it
in the shell. Before reading, verify the transcript path from `locate`.
A bare ID can find the transcript in a different project from the
listed metadata.

```sh
evener doctor sessions --json
evener doctor locate SESSION
evener doctor transcript SESSION --format outline
evener doctor transcript SESSION --range last:10
evener doctor jobs SESSION
evener doctor apilog SESSION --summary
```

For a duplicate ID, use `proj:PROJECT_ID:SESSION_ID` if the project name
allows it. Doctor rejects backslashes even on Unix. For such a project,
use a private copy of its directory outside `evener/projects/`, point
`--state-dir` to that copy, and pass the bare ID.

`current` is not accepted. Use `sessions --bucket "$project_id"` to narrow the listing. Passing a project directory under `evener/projects/` to `--state-dir` still lets doctor search sibling projects. A live process may not have finished writing. The output can contain private content.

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
Doctor reads `mutations/ID.json`. For older ACP turns, ask the hub
for `evener/mutation/status` through an authorized AppWire client with
`ref` and the original `clientMutationIds`. That check can also find
receipts in `acp.json`. Without a durable receipt, delivery remains uncertain. Verify the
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
with the user's approval. Open **New session → Advanced**,
select the Evener harness and turn **Log API requests** on. Reopen
the form in the same directory and turn logging off before the next
launch. The form can retain the choice. Leave the hub default alone.
For one CLI run, use `--api-log on`. Logs can contain private prompts and
responses. Protect delegate logs too. If a model listing failed before
session creation, Doctor may have no transcript to locate. Check a private
copy of `sessions/unattributed.api.jsonl` under the launch state directory
if available. That file can mix runs.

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
in the metadata. Copies can agree on every field. Establish the
original project independently, for example from a backup's recorded
path. Report any duplicate the hub can see before a restart. Keep the
copies intact until the operator resolves the conflict. Treat archived
prompts as evidence only.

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

## Check a browser shell call

Use the copy icon at the top right of the command or output block.
**Copy command** can include a directory change the display omits.
For foreground output, **Show … earlier lines** reveals folded text.
**Copy output** includes those lines within the retained excerpt
and any raw controls there. It omits browser-added exit lines and
truncation notes. For background work, use the arrow leaving a
square below the preview (**Open job log**, tooltip **Open**).

For a foreground command, check the exit footer when present.
A background launch only confirms that the job started. Check
the settled status in the preview or log and any reported exit
code. A nonzero exit can be expected, as with `grep` and no matches.

## Recover local shell output

Check the session that ran the command. **Jobs** lists its
background work. A completed foreground command can have retained
output without appearing there. Look for the full job ID in the
shell result, a notice, or the job list. Ask the user for the ID
only if the evidence is missing or fits several jobs.

An immediate `job_stop` receipt can say `cancelled` while the
process is still stopping. Check for a terminal record or completion
notice. A cancelled job can end with exit `-1`. For `stopped`,
check the reason before attributing the interruption.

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

Reading a snapshot grants no control and creates no subscription.
Evener normally notifies the owner. A hosted ACP child cannot wake
itself for completion. As that child, give your parent the job ID
and pending status before ending a turn with unfinished work.
A later run can receive queued notices.

For another owner's job, ask for the result or check retained
output. A native session watch can combine signals. Recheck the
target even if the frame names a different job. If the outcome
remains unknown, report the last observed status. For a delegate's
conversation use its session `transcript_ref`.

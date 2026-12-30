# Recover a version 1 transcript

Use `evener-dev transcript-v2-upgrade` when you still have the version 1
file. Evener [reads and writes version 2](../../agent/transcript/transcript.go).
Changing the version number by hand leaves provider records interleaved
with turns. The converter drops those records from the new file and
keeps the original bytes in a backup. If the file is missing, follow the
[recovery guide](../../docs/troubleshooting.md#a-transcript-is-gone).

## Identify the failure

Record the session reference, host, and error. A connected hub can
reject a history read. An unsupported header in saved history makes
`thread/read` with turns and `thread/turns/list` return
[`transcriptHistoryFailed`](../../appwire/errors.go) with “thread
history failed at entry 0”. Other failures can produce the same
message. The error supplies no turns. Keep the last good snapshot
and report the error outside the conversation.

- The [web client](../evener-hub/frontend/src/stores/threads.ts)
  can retain a previous view and record the failure. Without a view
  it can retry and stay on **Loading transcript**. A separate
  `transcriptIndexRebuilding` response means repair is underway.
- A [zoom column](../evener-hub/frontend/src/panes/zoom/Zoom.tsx)
  can show **Transcript unavailable** when its activity summary
  is unavailable. The [activity store](../../appwire-client/typescript/sessionActivityStore.ts)
  retries transient failures. A permanent refusal stops ordinary
  retries. A later successful collection read can prompt a new summary.

Keep the AppWire reference for the hub check. On the session's host,
set `session` to the bare session ID for Doctor. Use the service's
state environment. Doctor ignores the hub's `state_glob`. Set `bucket`
to the specific directory containing `sessions/`. For the standard
layout, `bucket` can also be the service's XDG state home. If several
projects contain this ID, set `session` to `proj:PROJECT:ID` for the
intended project under `evener/projects`.

```sh
evener doctor locate "${session:?}" --state-dir "${bucket:?}"
evener doctor transcript "${session:?}" --state-dir "${bucket:?}" --format outline
```

Check the path and confirm the format error. A lookup failure alone
doesn't establish that the file is missing.

Inspect the header privately. Require `kind` equal to `header`
and `format_version` equal to `1`. A v2 read error needs a separate
diagnosis.

Check that `session_id` in the header matches the intended session,
the ID in `ID.transcript.jsonl`, and `id` in any surviving `ID.meta.json`.
Stop on a mismatch. The converter and Doctor can both succeed on a
file that [restore rejects](../../agent/transcript/transcript.go).
Before changing live state, confirm that Doctor accepts the session ID
and the metadata is present and readable. The [hub's index](../evener-hub/internal/hubcore/past.go)
skips invalid IDs and unreadable or mismatched metadata. Conversion
repairs none of these problems.

## Rehearse on a private copy

1. Stop the service and all writers to the selected files, including
   session daemons that outlive the hub. Prevent automatic restarts.
   Keep a verified backup of the project state outside the scan root.
   Transcripts and backups can contain private messages and credentials.
2. Make a private working copy. Preserve modification times and the
   `sessions/` directory. For one session set `root` to the absolute
   path of the **copied file**, ending in `/sessions/ID.transcript.jsonl`.
   For a batch use a copied directory containing only the intended
   projects. Avoid symlinks.
3. From a trusted checkout, [build both binaries](../../docs/developing-evener/building.md).
   The installer omits the development tool.
   If you already have a matching `evener`, `make build-dev` alone
   builds the converter.

Set `since` to a positive Go duration covering the age of the selected
file, with time to finish the checks. For example, set `since=168h`
for a six-day-old transcript. Even an exact file path is subject to
the cutoff. Widen a batch window only after checking which additional
files it would include.

```sh
make build
./evener-dev transcript-v2-upgrade --root "${root:?set the copy root}" --since "${since:?}"
```

The [command](main.go) requires `--root` and accepts no positional
arguments. Without `--apply` it prepares conversions in memory and
writes no files. It searches recursively for regular
`*.transcript.jsonl` files directly inside any directory named
`sessions`. Even a backup tree inside the root can qualify.

Omitting `--since` selects the last `120h` by modification time.
Each invocation calculates a new cutoff. Copying without preserving
timestamps can bring old sessions into scope. If the target appears
in `skipped_old`, increase `since` and repeat the dry run on the same
file. Repeat the dry run whenever the root or window changes.

| Counter | What it counts |
| --- | --- |
| `candidates` | All matching files, including those with unreadable headers. |
| `skipped_current` | Files with a valid v2 header. The converter skips the body without checking it. |
| `skipped_old` | Recognized v1 files modified before the cutoff. The age test follows header identification. |
| `eligible` | Recent v1 files, counted before the backup and conversion checks. |
| `removed_api_calls` | Records omitted from prepared output, even in a dry run or if replacement fails. |
| `upgraded` | Successful replacements. Zero on a dry run. |
| `errors` | Failed candidates. Read the paths and reasons on standard error. |

A successful scan prints totals on standard output, without an inventory
of successful paths. A discovery failure stops the command before
conversion and prints no totals. Exit status `2` signals a flag or
usage error, `1` a scan or file failure, and `0` no reported errors.
Zero eligible files can mean the window excluded your session.

## Apply and verify

For one file require `candidates=1`, `eligible=1`, and `errors=0`.
For a batch match the counts to your inventory. Resolve every error.
Confirm that all writers remain stopped. As the transcript owner,
apply to the **working copy** after checking `root` again.

```sh
./evener-dev transcript-v2-upgrade --root "${root:?set the copy root}" --since "${since:?}" --apply
```

Expect `upgraded=1` for a single file or one upgrade per eligible
file in a batch. A failure leaves earlier conversions in place and
the command continues with later files. Inspect each reported path
and its `.v1.bak` sibling before retrying. Keep any existing backup.
If both names still point to the same v1 file, keep writers stopped.
Editing either name changes both. Retry on a fresh working copy of
the verified original. A second run skips a v2 file by its header.

Compare each `.v1.bak` with the original byte for byte. Set `bucket`
to the copied directory containing `sessions/` and `session` to the
bare ID for a standalone copy. A project under `evener/projects`
can also select siblings. Use `proj:PROJECT:ID` only where Doctor
can discover the named project.

```sh
./evener doctor locate "${session:?set the session}" --state-dir "${bucket:?set the copied bucket}"
```

Verify that the reported path is the converted copy before inspecting
the turns in order, including the last one.

```sh
./evener doctor transcript "${session:?}" --state-dir "${bucket:?}" --format outline
./evener doctor transcript "${session:?}" --state-dir "${bucket:?}" --range last:10
```

Before converting live state, obtain approval for the precise scope.
Repeat the backup, dry run, inventory, apply, and offline checks on the
intended root as the owner with writers stopped. The temporary file
must have the same owner and group as the original. Stop on unexpected
results. Keep all backups.

[Check the hub and daemon versions](../../docs/developing-evener/building.md#check-which-executable-runs-sessions)
and review pending work before restarting. The hub can restart a
crashed session and run accepted input. Keep the service stopped
until the operator approves that possibility. After restart, verify
the session in the browser and through an authenticated `thread/read`
request using the original AppWire reference and `includeTurns: true`.
Check earlier pages if necessary. A readable history alone cannot
prove the session will resume safely.

## Maintain the converter

The converter changes the header version and validates the result.
It decodes each `entry` with the current schema, assigns consecutive
sequence numbers starting at zero in file order, then re-encodes and
validates the entry. It discards `api_call` records without synthesizing
provider attempts. Only the backup preserves the original file. The
converter leaves `.api.jsonl`, `.meta.json`, and other artifacts alone.
An unknown record kind, invalid entry, or missing final newline fails
the conversion. Allow memory for the complete converted file.

A preexisting `.v1.bak` path blocks even the dry run for an eligible v1
file. On apply, the converter writes and syncs a temporary sibling with
the original permissions and supported metadata. It takes the publication
locks and rechecks the original bytes and file identity.

The converter creates `<filename>.v1.bak` as a hard link to the original
and syncs the file and directory. Both names refer to the complete v1
file until a single rename replaces the original path with v2. The
converter then syncs the directory again. If that last sync fails, the
command reports an error even though the v2 file is already visible.

Run `go test ./cmd/evener-transcript-v2-upgrade`. The [tests](main_test.go)
exercise real files, including long records, backup collisions, and
changes during conversion. Test a successful conversion and a refusal
in the same tree to check partial success.

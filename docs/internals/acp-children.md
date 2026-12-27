# ACP child sessions

A child runs its own harness process. The parent's worker owns its
ACP connection, archive, and session lock. This lets a parent ask
a follow-up while a child is idle, even if that harness cannot
restore a session after exit.

For [configuration](../product/acp-harnesses.md#delegate-to-another-harness)
and [call examples](../../internal/bundled/skills/operating-evener/references/external-harnesses.md#delegate-to-a-harness),
start with the parent profile. To debug a lost result, identify
three values from the start receipt.

| Field | Use |
| --- | --- |
| `child_id` | Identify the delegate (`dlg_…`) in the parent journal. |
| `run` | Read one generation. Pass this opaque receipt as `after_run` to target that generation. |
| `thread_ref` | Address the transcript on the hosting worker (`local:<childSessionID>`). |

Through an attached host, use the activity list's translated
`childRef` to open that transcript. The [hub](../../cmd/evener-hub/internal/appsource/remote_hub_refs.go)
translates declared references. Opaque tool results keep the
worker's own addresses.

## Trace a start

1. [Hub spawn](../../cmd/evener-hub/spawn.go) builds the worker
   environment with the variables declared by the parent and
   available allowed children. Lookup errors matching `os.ErrNotExist`
   skip that child. Each [profile](../../internal/acpprofile/profile.go)
   filters its harness environment again. A worker launched directly
   from the CLI inherits the caller's environment.
2. [The worker](../../cmd/evener/serve_acp.go) saves the admitted
   list in `MCPChildrenEnabled`. On resume it intersects that list
   with the current profile. A live worker retains its grants.
   [MCP dispatch](../../cmd/evener/serve_acp_surfaces.go) checks
   the binding before dispatch. A previously authorized parent
   can read and cancel after revocation. Starts and sends need a
   remaining grant and a live prompt. See [protocol refusals](acp-tools.md).
3. The [controller](../../agent/acpdelegate/controller.go) serializes
   admission under its mutex. After argument and protocol checks,
   it looks up the operation and `request_id` before checking
   shutdown, interruption, and limits. A matching request returns
   its saved receipt even on a later turn. Changed arguments give
   `conflict`. A prior refusal reserves no key.
4. [Start checks](../../agent/acpdelegate/admission.go) reject native
   Evener, then check the allowlist, installation and registration,
   launch block, effective launch configuration, four-child lifetime
   limit, and two-run concurrency limit. The driver checks the
   parent's working directory. An empty `EVENER_LAUNCH_CONFIG_ROOT`
   disables the user layer, an absolute path selects it, and an
   unset variable selects the default.
5. Commit creation, admission receipt, and run start together in
   `delegates.jsonl` before spawning. The descriptor records the
   harness, name, original brief, owner, and child session. Each run
   names its parent turn. The admission event changes no projection.
   The controller stays in the agent module and accesses ACP through
   the [driver](../../cmd/evener/serve_acp_delegates.go).
6. The driver opens the child archive with its lineage, starts the
   harness, and records the vendor group and session. A launch
   failure can produce a failed report with a diagnostic summary.
   Look for detail on the host. A refusal before admission creates
   no child.

## Read a result

The delegation tools return structured results and JSON text. A
tool refusal sets `isError` and returns `code` and `message` as JSON
text. Parse the code. Keep protocol errors separate.

| Call or result | Interpretation |
| --- | --- |
| `invalid_arguments` | Check the advertised fields. Names allow up to 200 bytes without control characters, briefs 1–16,384 bytes, and request IDs 1–128 bytes. |
| `not_installed` | Check registration and files. Only a registered profile missing a known program can supply an install hint. |
| `launch_blocked` or `admission_refused` | Inspect the connector or effective launch settings, respectively. Preserve sandbox requirements. |
| `unknown_child` or `unknown_run` | Check the parent journal, child ID, and receipt. |
| `after_run_stale` or `after_run_not_settled` | Read the manifest and latest run again. A stop rejects any mismatch with the latest receipt as stale. |
| `followup_limit`, `child_closed`, or `not_resumable` | Check for a spent second run, a pending or permanent stop, or an unavailable vendor session. |
| `parent_interrupted` or `shutting_down` | Check whether the turn or worker ended before admission. |

A `delegate_read` without `run` returns the latest run per child in
reverse creation order. Only a run read can wait. The worker clamps
`wait_ms` to 0–5000 and returns at most 32 KiB of text per page.
A cursor without its run, on the wrong run, or past the end gives
`invalid_cursor`.

[Capture](../../cmd/evener/serve_acp_updates.go) retains up to
256 KiB of trailing assistant text on a UTF-8 boundary. A new tool
call or an update to a tracked call resets the buffer. Duplicate
calls and updates to unknown IDs leave it alone. `truncated` marks
capture loss. `next_cursor` marks more retained text.

The worker starts its two-minute timer after prompt dispatch.
Deadline and observed-call breaches request cancellation with
a five-second grace period. A normal end during deadline grace
can still succeed. The 65th distinct call triggers
`observed_activity_limit`. An item overflow fails the run as
`unavailable`.

If the worker cannot flush transcript updates or finish the
turn in the archive, it marks execution uncertain. An otherwise
successful report becomes `failed` with reason `unavailable`.
A failed or cancelled run can retain its original outcome and
reason in `delegate_read`.

The controller records preparation, finish, and delivery
acknowledgment together on ordinary settlement. The parent polls
for the result. A normal completion can win a race with
single-run cancellation. A permanent stop forces a stopped
outcome and skips preparation once the journal records
`PhaseStopping`. A run can still finish normally while its stop
waits in memory.

Vendor limits (`acp_max_tokens` and `acp_max_turn_requests`),
refusal, and authentication errors fail the run. A peer cancellation reports `parent_interrupt`. Check
the outcome even when a report contains text.

## Send once or stop

A resident child can take a second prompt. To reestablish a lost
session, the controller checks admission again, releases its lock
during vendor resume, then checks for concurrent changes before
committing the follow-up. Failed vendor resume closes the child
with `resume_failed` and refuses the send as `not_resumable`. The
second generation spends the only follow-up. The first report
remains addressable. Closing an idle child can change the latest
report's phase and resumability without changing its outcome.

In Full mode, Manager or peer messaging can share the
`delegate_send` name. With both routes available, `input_mode`
selects the hub. Without it, `child_id` selects the ACP child.
Otherwise either `to` or `ref` routes the call to the hub.
Both hub schemas require `to` as the recipient. A `ref` field
affects routing only. For an ACP child, send `child_id`,
`after_run`, `brief`, and `request_id`.

[Stop handling](../../agent/acpdelegate/fence.go) distinguishes
three cases.

- `delegate_stop` records a `cancel_requested` receipt before
  cancellation. A new request for a settled run returns
  `already_settled` without recording a key. AppWire's
  `evener/delegate/stop` targets the current run by delegate ID.
- An interrupt marks the parent turn and captures its open child
  runs under the admission lock. A racing start on that turn
  must either enter the captured set or fail admission.
- `evener/jobs/stop` with `owned_delegate` closes the child
  permanently. Duplicate requests join the same close. Others
  queue in order and block sends to their targets. A
  `stop_requested` response can precede a durable stop request.
  After a crash, verify the outcome and reissue a queued stop
  if needed. For a running child, record the subtree stop,
  settle the run, release its resources, close resumability,
  and complete the recorded stop. An idle child needs no new
  run outcome. Check for `stopped` or `already_closed`.

## Recover the tree

A parent harness can exit while its worker is still serving reads.
Children can continue running and spending. Check **Agents** before
retrying. [Resume](../../cmd/evener-hub/app_threadlifecycle.go) can
reuse the readable worker without restarting the harness. Shut down
the parent when ready to end child work.

[Worker shutdown](../../cmd/evener/serve_acp_worker.go) drains
children. An intentional shutdown blocks new work and closes
resumability. A bare termination signal retires processes without
that permanent stop.

On restart, [reconcile](../../agent/acpdelegate/reconcile.go) even
when the parent opens for history alone. The driver attempts to
reap the previous vendor group and recover lost jobs. It opens
the [child archive](../../internal/acpbridge/store.go), which can
create missing records after a crash between admission and spawn.
Respect deletion markers. A deleted child's processes can still
need cleanup. Settle abandoned runs as failed with `unavailable`,
complete stranded stops, and close children that lack recorded
resume support or a vendor ID.

If a permanent stop reached the journal before the crash and
the run was still open, check both records. `delegate_read`
reports the abandoned run as `failed` with reason `unavailable`.
The [journal reader](../../agent/internal/delegatestore/fold.go)
applies the pending stop to that finish. The child’s latest
outcome in the Agents data is `stopped` with reason
`stopped_by_parent`. Check for the stop completion event to
confirm that recovery finished.

For a stale **Agents** view, check descendant transcript updates
and the parent's delegate and activity events. Live counts can
precede the saved list. Verify the child's own harness and ancestry.
[Archived ACP children](../../cmd/evener-hub/acp_archive.go)
remain readable and cannot resume independently. Keep native
subagent capabilities separate.

[Session deletion](../../cmd/evener-hub/app_session_delete.go)
expands an ACP root to its children when `includeChildren` is set.
[Project cleanup](../../cmd/evener-hub/project_delete.go) uses
lineage and the committed journal to find children, including
those without metadata. Check ownership, reserve targets, and
confirm every claimed vendor group has exited before unlinking
files. Delete children first. After partial cleanup, retry the
recorded generation and inspect both deleted and skipped IDs.

## Verify a change

Run the controller and scripted worker checks first.

```sh
go test ./agent/acpdelegate
go test -run '^Test(ServeACPDelegation|ServeACPFullHubDelegateSendRouting|ACPDelegate)' \
  -skip '^TestServeACPDelegation(Loopback|InstalledAdapter)' ./cmd/evener
```

Cover concurrent equal keys, narrowed access after restart, a
stop during resume, permission cancellation, and recovery after
partial deletion. Check that grants and secrets stay out of
journals and reports. For a new adapter, verify a real launch,
paged report, one follow-up, cancellation, and restart with a
controlled provider. Record which side ran each adapter. A
successful child run alone cannot qualify the parent as a caller.

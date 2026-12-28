# ACP launch diagnostics

Start with the [action that failed](../product/acp-harnesses.md#diagnose-a-harness-that-will-not-start).
Keep three questions separate. What prevented the launch? Could
a vendor session already exist? Which record did the reader see?

## Decide whether a start was refused

[The client](../../internal/acpclient/launch_error.go) tracks
`spawn`, `initialize`, `session_new`, `session_resume`, and `running`.
Its `LaunchError` preserves the underlying cause without adding
stderr or the peer's reply to the error string. A peer can reply
before a deadline yet reach the caller as an SDK error. The reply
watcher checks the wire while the request is in flight.

For a fresh start, `Refused()` requires confirmed exit and a
`session/new` state other than pending.

- A failed write counts as unsent if the bytes written do not
  form valid JSON. A missing final newline alone proves nothing.
- A matching error response or an unambiguous answer without a
  session ID can establish that the harness created no session.
- Keep the outcome uncertain after a failed bind if the client
  cannot confirm exit or rule out a session on the peer.

To prove refusal after sending `session/new`, the watcher
considers the first response the SDK can route to that request.
It requires an exact ID match. For example, a reply to `2.0`
for request `2` cannot prove refusal. The SDK can still deliver
a valid session ID and complete the launch.

Blank lines and malformed frames clearly unrelated to the
request do not decide the case. Once the request goes out,
a line over 1 MiB, unreadable JSON, a malformed answer naming
the request, or a dropped response that could carry a session
ID can stop the check. No later error restores proof of refusal.
Record a peer error only for the binding request in flight.

[The worker](../../cmd/evener/serve_acp.go) uses exit 80 for
`ErrStartAuthRequired`. It uses 81 for a refused launch or a
failure in its open path before calling the client. The hub can
recognize both as refusals. A diagnostic class alone cannot
establish the result. Keep the draft's retry status and mutation
ID with the error.

### Keep a report with its draft

[Start handling](../../cmd/evener-hub/app_threadlifecycle.go) can
return `diagnostic` and `diagnosticText` in error data even when
the caller supplied no key. For a keyed start, distinguish
`mutationOutcome: notAccepted` from `unknown`. An unknown outcome
with `retryDisposition: blocked` rules out a safe replay.

- The [browser](../../cmd/evener-hub/frontend/src/panes/spawn/startThread.ts)
  drops the pending key on an ordinary refusal or blocked retry.
  If a retry cannot reach the host (`sessionUnavailable`), a
  refusal of this attempt leaves the earlier one in doubt.
  [New Session](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx)
  keeps a report in its draft for the submitted host and harness.
  Switching away hides it. Restoring both selections reveals it.
  Beginning another attempt clears it.
- [iPhone](../../ios/Packages/EvenerKit/Sources/EvenerCore/Launch/LaunchStore.swift)
  clears the report when either selection changes. Changing back
  cannot recover it. Refreshing the host list preserves a blocked
  start's message and report. An uncertain draft can keep its hub
  message even if the host loses support for safe retries. Check
  the current retry status before acting on that message.

## Trace the evidence

[Diagnose](../../internal/acplaunch/diagnose.go) combines a launch
error with a fresh inventory inspection. A change to the registry
or executables between launch and inspection can affect the report.
Compare `initialize` identity (the connector or native peer) with
the agent version probe. Check the actual path and symlink target
for each copy of the agent and Node. A service and an interactive
shell can pick different copies. Use typed errors and inventory
facts to classify failures. Vendor wording can change.

Keep record types and rendering in `internal/acpdiag` so Doctor
can read reports without the ACP SDK. Keep client errors in
`internal/acpclient`. Only `internal/acplaunch` needs both to
build a diagnostic. It skips a cancelled launch unless the caller
requests `KeepCancelled` for a handoff.

[Classification](../../internal/acplaunch/classify.go) takes the
first match. Sandbox refusal wins. Before resolution, inspect the
registry error, registration, missing operator program, unavailable
managed connector, then missing manual executable. After resolution,
check spawn, authentication, protocol, peer response, timeout, then
a confirmed independent exit after spawn. Use `unknown` when none
fits. The version probe runs only for a resolved profile and can
outlast the failed operation.

| Source | Where to look |
| --- | --- |
| Hub refuses a profile or the sandbox blocks launch | Check the action's error data. These refusals skip the agent and version probe and write no profile record. A launch file read error can lack a harness diagnostic. |
| Hub starts a fresh worker | [Spawn](../../cmd/evener-hub/spawn.go) passes `EVENER_ACP_DIAGNOSTIC_FILE` with a path beside the daemon log. A failed worker can leave a report. The hub reads it after an early exit, records it, and removes the temporary file. An older worker can leave none. |
| Startup misses the hub's deadline | The hub asks the worker to stop before escalating. It can reclassify a report as `timed_out`. It discards the handoff on caller cancellation in this path. |
| Direct start, resume, or delegated launch | The worker can record the profile failure itself. A classified child launch failure gives the parent the class and rendered summary. A refusal before child admission creates no record. |
| [Settings check](../../cmd/evener-hub/app_harness_probe.go) | The hub records a failed probe, including a login requirement. An earlier lookup or sandbox refusal can leave the old record in place. |
| [Shell check](../../cmd/evener/harness_check.go) | A 45-second context bounds the live check. A separate version probe can follow. Success and failure both leave the profile record untouched. |

The [profile record](../../internal/acpdiag/record.go) lives at
`harness-diagnostics/<id>.json` under the host account's state root.
Validate the ID before building the path. Replace the whole file
atomically with mode `0600`. Concurrent writes leave one record.
A successful open, successful Settings connection check, **Stop
offering**, or **Remove** clears it. Loading derives `next_step`
again. A stale or unreadable file never gates a launch.

A [thread report](../../internal/acpbridge/harness_failure.go)
lives beside `acp.json` in `acp-harness-failure.json`. This keeps
a diagnostic write failure from faulting the session journal.
An unexpected harness exit or failed restore can leave both
thread and profile reports. An exit caused by Evener leaves no
new exit report. A successful restore clears the thread report.
A failed restore replaces it or clears it when no new diagnostic
exists. Preserve readable history when this file is corrupt.
Deleting the thread removes its copy.

## Keep private output out of summaries

[Summary](../../internal/acpdiag/diagnostic.go) explicitly selects
the fields it retains. Add new fields to the full report first.
Check the profile, time, launcher, directory, class, next step,
stage, `elapsed_ms`, and versions. Exit code or signal requires
a confirmed exit. Distinguish a harness that exited on its own
from teardown by Evener. The inventory can include paths, resolved
symlinks, and other program candidates. Check `not_executable`
as well as `shadowed`.

Detail adds the account, `PATH`, declared variable names and
whether each was set, peer error, stderr, and Evener's own error
text, including registry errors. Treat all of it as private.
A variable's value has no dedicated field, but a harness or
parser can echo sensitive input.

- [Drain stderr](../../internal/acpclient/session.go) throughout
  the session into a 16 KiB tail. A failure can wait for the last
  bytes until 500 ms after reap. Closing a running process
  skips that wait. Closing after an independent exit shares the
  same deadline. If the tail wrapped, discard
  through the first newline to avoid exposing a partial secret.
- [Scrubbing](../../internal/acpclient/scrub.go) repairs invalid
  UTF-8 and removes terminal escapes and control bytes except
  tabs and newlines. It replaces known values at least eight
  bytes long, preferring the longest match. Inputs include
  declared environment values, arguments after the program
  name, and MCP stdio environment values. Shorter values,
  transformed secrets, and secrets read by the harness can remain.
- Limit peer messages to 4 KiB. Omit oversized peer data.
  Scrub JSON strings and keys after decoding so escaping cannot
  conceal a match. Keep peer output out of errors and logs.

## Check each reader

[AppWire conversion](../../internal/acpdiag/diagwire) maps record
keys to camel case, adds a headline, and converts time to epoch
milliseconds. Omit a zero timestamp.

- [Doctor](../../agent/doctor/harnesses.go) exposes full failures
  to the host CLI. The agent tool receives summaries of saved
  failures. Current probe errors can still quote output. A damaged
  record produces `record_error` without hiding other profiles.
- The [Settings inventory](../../cmd/evener-hub/app_harness_admin.go)
  includes a summary or omits an unreadable record. Expanding
  [Harness output](../../cmd/evener-hub/frontend/src/panes/settings/sections/harnessLastFailure.tsx)
  requests `evener/harness/diagnostic` on the selected host.
  A missing record gives an empty reply. An unreadable one gives
  an unavailable error. Reopening retries a failed read and
  reuses a ready reply. A new failure can briefly put newer
  output beside the last poll's headline. Copy uses the returned
  text so it can run in the user's click handler.
- A failed start or resume can carry full detail in error data.
  The browser and iPhone show a headline and next step. They
  initially collapse the report. The browser offers a copy
  control. The iPhone offers selectable text.
- `thread/read` can include the thread's own detail even after
  the worker exits. The [saved read](../../cmd/evener-hub/app_threadread.go)
  can still load the report if the metadata file is corrupt.
  Keep `harnessFailure` and `harnessFailureText` out of `thread/list`
  and saved metadata previews. The [owner](../../server/appwire_acp_status.go)
  sends `evener/thread/resync` on publishing the failure title
  and again on publishing the report, in either order. Refresh
  an open conversation on each signal.
  [The iPhone composer](../../ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessDiagnosticPlacement.swift)
  gives a refused resume priority over the saved report on the
  reconnect bar. It shows the report in only one place.

## Verify changes offline

```sh
go test -skip '^TestLiveProfile' ./internal/acpdiag/... ./internal/acplaunch ./internal/acpclient
go test -run 'Harnesses|HarnessReport' ./agent/doctor ./cmd/evener-doctor
go test -run 'HarnessCheck|ACPStart|DelegateChildFailure' ./cmd/evener
```

Use scripted peers to cover a partial request, an unanswered
request, malformed replies, an exit during a turn, and stderr
still held by a descendant. Check short and long secret markers,
truncated records, and a different failure arriving during an
expanded read. Verify both the stored report and the absence of
private markers on summary surfaces.

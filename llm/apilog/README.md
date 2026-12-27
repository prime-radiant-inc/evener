# Provider attempts

Use the transcript to reconstruct what the agent did. Use the private API
log to investigate a provider call. Keeping the two files separate lets
the hub open history and the agent search turns without loading repeated
copies of the prompt, tool definitions, and response bytes.

## Find a call

Both files live in `<state-dir>/sessions/` on the session host.

- `<id>.transcript.jsonl` starts with a version 2 header. Each subsequent
  record is an `entry`. Its `turn` can hold instructions, reasoning, replies,
  tool calls and results, or state changes such as compaction and delegate
  notifications. The [transcript reader](../../agent/transcript/transcript.go)
  rejects other record kinds, including legacy `api_call`. The separate
  [upgrade command](../../cmd/evener-transcript-v2-upgrade/main.go) drops
  those records when converting v1. It cannot recover a wire log.
- `<id>.api.jsonl` holds version 1 attempt and settlement records when
  recording is on. [Hub policy](../../docs/internals/evener-hub-operations.md#api-request-logging)
  and the CLI flag `--api-log on|off` select recording at launch. The
  default is off. A session may leave an empty file, or records from only
  some runs under one ID.

On the session host, run `evener doctor sessions --json` and set
`session` to the returned `transcript_ref`. A session without metadata
can be absent from both arrays. If its transcript survives and you know
the ID, use that ID or a [qualified selector](../../docs/cli.md#doctor-session-selectors)
even if the row or reference is missing. Under `evener/projects/`,
prefer `proj:PROJECT_ID:SESSION_ID` for a known project. For a standalone
directory with its own `sessions/`, use `local:SESSION_ID` or the bare
ID and supply the same `--state-dir DIR` on every command.

Run `evener doctor locate "$session"` and
verify the transcript and API log paths. A bare ID can find a surviving
transcript in a different project from the listed metadata. Then run
`evener doctor apilog "$session" --summary`.
To trace a turn, look for `turn.attempt_group_id` in its transcript entry
and match it to `attempt_group_id` in `evener doctor apilog "$session" --json`.
An agent can request a narrow `read_transcript` range with `format: "jsonl"`
and inspect `content` for the entry. A group ID does not guarantee a
recording.

A rejection, retry, and successful fallback can share a group. A model
listing can have its own group, so counting groups can overstate the
number of generation requests. Delegates share the production client
but can write separate logs under their own IDs. An early model listing
can reach `sessions/unattributed.api.jsonl` in the launch state directory
before a root session has an ID. If no transcript exists, Doctor cannot
locate the attempt by session. Inspect a private copy of that log if it
exists. It can mix runs and also receives records with unsuitable session
IDs. A complete attempt record can omit `response` when the logger has
no response evidence.

Doctor scans the file but retains only the last 100 matching calls and,
separately, the last 100 settlements. Check `calls_truncated` and
`settlements.truncated` before drawing conclusions. Each retained attempt
has a `settlement_state`. A matched settlement gives `settled`. Without
one, clean EOF gives `unsettled` and an incomplete tail gives
`unknown_outside_range`. A live writer may still settle the call. A
missing row alone cannot establish a crash, a refund, or a safe retry.

Doctor reports metadata. The public `read_transcript` tool rejects
`source`, `attempt_id`, and `body`. The browser's tool inputs and outputs
describe agent actions. Keep provider payloads out of these views. If
authorized to examine a body, work on a private copy, select the exact
`attempt_id` locally, and [protect any extracts](../../docs/security.md#share-diagnostics-safely).

## Record an attempt

1. Bind the session with `llm.WithAPILogContext`. The session logger
   routes absent or unsafe file names to `unattributed.api.jsonl`.
   [The agent](../../agent/session_model_call.go) supplies an
   `APIAttemptGroup` before the model call. Keep that group across retries,
   full-history continuation fallback, and model fallback for the same
   request. Settle it before starting a new request after compaction.
   [Logger middleware](../apilog.go) owns settlement only when it creates
   the group. The first sink binding wins.
2. Use [DoWithAPIAttempts](../providers/internal/transport/http_attempts.go)
   for HTTP. With a recording sink, each wrapped `RoundTrip`, including
   a redirect hop, gets a fresh `attempt_id` and a one-based `attempt_index`.
   Record bytes observed at the transport. Rebuilding the high-level
   request would miss adapter changes. With recording off, the transport
   can still stamp the protocol on the turn.
3. Complete each attempt once on success, rejection, timeout, cancellation,
   or failure. For streams, capture the terminal result before handing it
   on. Completion can wait for request bodies and trailers so credentials
   discovered late also apply to pending redirect records. The next
   `DoWithAPIAttempts` in the group waits for pending attempts.
4. Settle the outer call once. [The coordinator](../api_attempt.go)
   waits for pending appends and adds an `attempt_group_settlement`.
   It leaves attempt records intact. Preserve the original provider
   result and retry decision if recording fails.

## Interpret a record

[Record types](record.go) distinguish the attempt from the outer result.

| Record | What to inspect |
| --- | --- |
| `api_attempt` | Start time, latency in milliseconds, provider instance, requested model, method, sanitized endpoint, request headers and body. Check the history mode, protocol, endpoint family, and pruned fields when present. |
| Optional `response` | Status, observed body (including error or stream bytes), and available parsed fields such as model, finish reason, usage, text length in bytes, and tool call count. Preserve missing counts as unknown. |
| `attempt_group_settlement` | Group ID, settlement time, final attempt count, final attempt ID if the count is positive, outcome, and optional `forensic_incomplete`. A bound sink can record a group with zero attempts. |

Attempt outcomes are `success`, `provider_rejection`, `transport_failure`,
`provider_timeout`, `caller_cancellation`, and `response_decoding_failure`.
Use `error_class` when present. A 429 alone cannot distinguish rate
limiting from exhausted quota. Look for sandbox denials, failed job
notifications, and hub faults in their own records.

`SettleResult` records success on a nil error. On error, a canceled
context or exhausted run budget takes precedence. Otherwise it uses
the last attempt's outcome, falling back to `transport_failure` if none
exists. A settlement can therefore differ from the final attempt.

## Protect credentials and check completeness

Use `credential_headers` for custom credentials. Ordinary `headers` can
appear in the file. The [sanitizer](../api_attempt_sanitize.go) filters
known credential headers, cookies, and recognized credential evidence
in provider fields and errors. The endpoint retains scheme, host, and
path. `MarshalRecord` checks for forbidden evidence again. These checks
cannot identify arbitrary secrets in prompts, source files, or replies.

[Headers](header.go) and [bodies](body.go) store `utf8` or `base64` data
and the decoded `byte_count`. Check each body's flags independently.

- `credential_values_excluded: true` means the entire body was withheld.
  A zero byte count here says nothing about the original length.
- Otherwise `exact: false` means the capture may be partial. Even
  `exact: true` describes the transport's view. It cannot establish
  what the provider processed after a disconnect.

## Ownership, writes, and recovery

Reserve the file before publishing or restoring the session. On Linux
and macOS, [openPrivateAPILogFile](../apilog_open_unix.go) refuses a
symlink at the final path, checks for a regular file, takes a nonblocking
exclusive lock, and sets mode `0600`. The logger requests `0700` for new
directories. It leaves an existing shared directory's mode alone. The
ownership-only logger uses the same open and recovery path.

The writer limits each encoded record to 128 MiB before the newline.
An attempt append writes to the OS. Settlement syncs the file. Release
and close also sync outstanding writes. A power failure can lose the
unsynced tail. An append failure marks the group incomplete if a later
settlement can still record it. A failed write or sync during append
stops further writes through that logger. Check the failure observer
or daemon warnings even if the provider call succeeded.

Preserve a private copy before resuming if a torn write matters.
On open, [ScanRecovery](codec.go) checks the append boundary. Even with
recording off, the logger truncates a recoverable final fragment. A file
containing just that fragment becomes empty. An invalid complete record
at the boundary or an oversized fragment prevents opening.

Use `evener doctor apilog "$session" --validate --json` for a full scan.
Check `partial_tail` separately. With only a trailing fragment and no
invalid complete records, the command reports `clean: true` and exits
zero. The default decoder validates body contents. `WithMetadataOnly`
skips that work, so a summary cannot certify the bytes.

## Test changes without a provider

Use scripted transports to check redirects, late credentials, partial
streams, binary bodies, cancellation, and retries. Exercise the lock,
failed appends, sync count, and reopen after a torn write. Verify the
turn joins its group and ordinary transcript reads tolerate a missing
API log. From the repository root run

```sh
go test ./llm/apilog ./llm/providers/internal/transport
go test ./llm ./agent ./agent/doctor ./agent/transcript -run 'Test.*(APILog|APIAttempt|APIHealth|UnsupportedFormat)'
```

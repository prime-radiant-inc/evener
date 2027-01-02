# Doctor runbooks

Use a runbook to answer one question about saved work. For example,
a user reports that an agent has retried the same action for an hour.
Run the [batch check](../automation.md#check-saved-sessions-for-repeated-failures)
and inspect the affected turns. A loop warning establishes that the
runtime detected repetition. Compare the work before and after the
warning to see whether the session made progress.

## Follow the request

The [doctor persona](../../internal/bundled/agents/doctor.md) uses
Evener's ordinary agent loop. A caller can delegate the investigation
of one session or ask for a sweep. The
[skill](../../internal/bundled/skills/doctoring-evener/SKILL.md)
explains how to collect evidence and report findings. The operator
chooses the scope. The runbook schedules nothing and grants no new
permissions.

The [CLI dispatcher](../../cmd/evener/main.go) calls `Run` in
[cmd/evener-doctor](../../cmd/evener-doctor/main.go). The
[agent tool](../../agent/internal/doctortool/doctor.go) runs in process.
Both call [agent/doctor](../../agent/doctor/) and load the runbook
from the [embedded skills](../../internal/bundled/bundled.go).
The tool needs no `evener` on `PATH`. The CLI can examine
saved sessions with the hub stopped.

Keep readers under `agent/` so Go lets them import the internal
journal packages. Expose a typed report to the command and tool.
Use the runtime's readers and reducers. Opening a writable store can
repair a torn journal and change the evidence. A diagnosis should
leave the source intact. Verify current activity separately through
the hub before calling a session stuck.

## Select the evidence

| Question | Where to look |
| --- | --- |
| Which records belong to this session? | [Locate](../../agent/doctor/locate.go) resolves actual directories. A bare ID or `local:ID` can match several projects. Use `proj:PROJECT:ID` to disambiguate. Empty selectors and `current` fail. |
| What did the model request? | [Transcript](../../agent/doctor/transcript.go) distinguishes direct calls, retained nested calls, and names mentioned in assistant prose. Read results for evidence of execution. Resolve the configured result tool before interpreting a reply. |
| What did the provider return? | [API log](../../agent/doctor/apilog.go) reports recorded attempts and settlements. Check whether the session recorded any attempts before interpreting a zero. |
| Where did a delegate or observer run? | [Tree](../../agent/doctor/tree.go) follows stable delegate records and can include observers. Use the child's own transcript reference. A child can live in a different project. |
| Did a watch lose a message? | [Watches](../../agent/doctor/watches.go) compares pending updates by key and sequence. For each watch it keeps the last terminal event by sequence per delivery ID. A count of pending lines cannot tell you how many sends arrived. |

Use [ResolveStateBase](../../agent/doctor/statedir.go) for the CLI.
An explicit `--state-dir` takes precedence over `EVENER_STATE_DIR`,
then the XDG state home or `~/.local/state`. Use the resolved paths
from `locate`. Under a project or scratch directory, the transcript,
metadata, and API log share the prefix `sessions/ID.`. The job journal
is `sessions/ID/jobs.jsonl`. Stable delegates use the root session's
`delegates.jsonl`. Avoid deriving project names or file paths from the
working directory.

A [session sweep](../../agent/doctor/sessions.go) starts with metadata.
For a known transcript without metadata, select it explicitly.
[Lookup](../../agent/doctor/locate.go) follows transcripts, so even
a single listed row can point to a different project from a bare ID
lookup. Verify the resolved path with `locate`. A standalone state
directory with its own `sessions/` has no project ID. Use `local:ID`
or the bare ID with the same `--state-dir` throughout.

Under `evener/projects/`, prefer `proj:PROJECT:ID`.
The `bucket` field identifies the project on a readable row.
An `unreadable` row lacks that field. Inspect `error`. For each
candidate, set `project_id` to the exact project directory name and
run `evener doctor sessions --bucket "$project_id" --json`.
[RefFor](../../agent/internal/bucketref/bucketref.go) leaves `transcript_ref`
empty for legacy names outside the agent's project ID alphabet. Doctor's
[selector parser](../../agent/doctor/selector.go) accepts a broader set
of directory names. Keep that distinction when presenting a follow-up
command. A comma in a name can split an `audit --sessions` list.
The parser rejects backslashes even in a single quoted selector.
For those names, isolate a private copy of the project directory outside
`evener/projects/` and use `--state-dir` with the bare ID.

Use `runaway_drops` to identify sends stopped by the depth limit.
A prior hop in a diagnostic chain can reflect normal feedback. The
chain can also lose entries. The
[watch runtime](../../agent/internal/supervision/jobmgr/watch_send.go) distinguishes feedback in
the current generation from prior deliveries across generations that
count toward the limit. A watch without a send target can stop a
chain without producing a dropped-send record.

## Change a check

1. Follow the [authoring guide](../../internal/bundled/skills/doctoring-evener/references/writing-runbooks.md).
   Put the file under `internal/bundled/skills/doctoring-evener/runbooks/`.
   Keep thresholds in the runbook and interpretation in its manual steps.
2. Trace `ParseRunbookFromFS`, `ParseRunbook`, and `RunAudit` in
   [audit.go](../../agent/doctor/audit.go). Each selected session
   needs a [health report](../../agent/doctor/health.go), even for
   manual-only checks. API metrics require extra reads. The driver
   loads the requested sources before testing any conditions.
3. Check the [finding contract](../../internal/bundled/skills/doctoring-evener/references/finding-contract.md).
   One matching check can cover many sessions. The signature includes
   the normalized title and the audit week. Renaming a check can split
   a trend. Colliding titles can merge unrelated results.
4. Rebuild before testing the embedded copy. Exercise a healthy case,
   a failing case, an unreadable session, and a manual check. The
   [bundled checks](../../cmd/evener-doctor/study_runbooks_test.go)
   cover thresholds on both sides of the decision.

```sh
go test ./agent/doctor ./cmd/evener-doctor
go test ./agent -run 'Test(DoctorEvener|UseSkillDoc_BundledDoctoringEvener)'
```

If you add a metric, update the resolver, source selection, examples,
and tests together. If you change an artifact, update the
[data model](../../internal/bundled/skills/doctoring-evener/references/data-model.md)
and check old records as well as new ones. Hand-written mirrors, such
as the [mutation reader](../../agent/doctor/mutations.go), need parity
tests because Go cannot detect a change in a private disk format.

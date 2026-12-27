---
name: doctoring-evener
description: Use when diagnosing an Evener session, job, watch, or session tree, investigating watch runaways, dropped deliveries, stuck turns, or authoring doctor runbooks.
---

# Diagnose an Evener session

Before inspecting a session, load
`use_skill(skill_name="doctoring-evener", doc="references/data-model.md")`.
Use `doctor_evener` to inspect saved state. A text search counts mentions
of a tool as well as calls, and several pending watch updates can produce
one delivery. Use the runtime's readers for both.

## Investigate a report

1. Identify the affected session and load the relevant runbook with
   `use_skill(skill_name="doctoring-evener", doc="runbooks/<name>.md")`.
2. Inspect the saved records with `doctor_evener`. Report the scope,
   unreadable records, and anything that needs a live check.
3. Compare the results with the runbook. Complete its manual checks.
4. Emit a Finding only for each confirmed, actionable problem. A healthy
   run produces zero findings.
5. Tell the caller what you checked and how to reproduce it. State any
   uncertainty that remains.

## Select the evidence

Call the tool in process. It works even if the shell cannot find `evener`.
Pass the command and options as separate fields. For example, start with
`{"command":"sessions","since":"48h"}`. Copy a returned `transcript_ref`
into `selector` for a session check. Use a form such as
`{"command":"transcript","selector":"SESSION_ID","range":"last:10"}`
after substituting the ID.

If `transcript_ref` is empty, use `session_id`. A bare ID and `local:ID`
both search across projects. Use `proj:PROJECT_ID:ID`
to resolve ambiguity. Omit `selector` on commands without `<sel>` below.
Session checks inherit the session's state root. A permitted `state_dir`
can override it. Omit that field for `plugins`, `harnesses`, and `lifecycle`.

The tool's `sessions` command defaults to 168 hours. Check `truncated` and
`unreadable_truncated`. Each list can contain at most 500 rows. Check
`total_rows` and `total_unreadable_rows` when present, then narrow by
`bucket` or time. A short list cannot rule out an older session. The CLI
lists all dates by default. It also has two commands the tool lacks,
`schedules` and `reconstruct`.

Results are structured. Omit `json` and `format`. If the output starts
with a truncation warning, only the last 600,000 characters remain. The
JSON can be incomplete. Narrow the query if the command supports it.
`mutations` has no row filter. Check the retained full output if available.
Otherwise have the operator run `evener doctor mutations SESSION --json`
against the same state directory. A clipped result can hide a receipt.

| Command | Evidence | Options |
| --- | --- | --- |
| `sessions` | Recent activity, model, turn count, outcome, and unreadable sessions | `since`, `bucket` |
| `locate <sel>` | Paths to the session's files | |
| `transcript <sel>` | Turns and tool results, recorded request counts, or health metrics | `count`, `health`, `range`, `text_max`, `full_text` |
| `apilog <sel>` | Provider attempts, usage, failures, retry groups, or structural problems | `empty`, `errors`, `cache_spikes`, `threshold`, `summary`, `validate`, `health`, `recompute` |
| `jobs <sel>` | Job state, reason, exit, output size, timing, and ownership | `job_id` |
| `mutations <sel>` | Receipts, pending work, queue order, and holds | |
| `watches <sel>` | Settled deliveries, runaway drops, and target job state | `watch_id`, `self_loops` |
| `tree <sel>` | Delegate and observer relationships across projects | `depth`, `observers` |
| `turnids` | Reserved turn IDs that can collide with entry positions | `since`, `bucket` |
| `audit` | Findings, pattern counts, and steps to review manually | `runbook` and either `sessions` (comma-separated selectors) or `since` |
| `plugins` | Default plugin store, marketplaces, components, and upgrade settings. A temporary file tests write access. | |
| `harnesses` | Launch readiness and latest failure summary for each external harness | `harness` |
| `lifecycle` | Declared states and legal transitions, including terminal states | |

Use `lifecycle` before treating an unfamiliar state as a bug. For individual
arguments, consult the tool's schema.

## Check what a report proves

- **Repetition.** Check `calls` and `nested_code_calls` for recorded
  requests. Check results for direct calls. A `run_code` result covers
  the cell. Check `code_calls[].omitted_calls` for gaps. Report nested
  outcomes only when saved output or a verified effect establishes
  them. A partial response can preserve repeated calls as text.
  If a turn ends in an ellipsis, select a narrow range (`range: "last:1"`
  for the final turn) and set `full_text: true` to lift the 200-byte
  preview limit.
- **Missing input.** For the first message in a local `thread/start`, match
  `result.turn.id` to `stable_turn_id` if available. Consider only
  journal entries whose `method` is `turn/start`. The creation ID
  belongs to the hub. For direct turn requests, look up the sent
  `params.clientMutationId` under `client_mutation_id`.
  In a browser outbox row, use a nonempty `payload.clientMutationId`
  first, then fall back to the row's `clientMutationId`.
  A missing receipt leaves delivery uncertain. Inspect the transcript and
  effects before suggesting a retry.
- **Empty response.** `apilog` with `health: true` reads recorded counts.
  In a separate call use `recompute: true` to recheck zero counts against
  supported response bodies. Compare `recomputed_text_length` and
  `recomputed_tool_calls` with the recorded values. Missing recomputed
  fields mean no successful recheck. The `quota` count can miss older or
  midstream failures.
- **Incomplete report.** Filters preserve whole-session totals. The API
  report keeps the last 100 matching attempts. Check `matching_calls` and
  `calls_truncated`. Use `validate: true` separately for structural errors.
- **Why a model chose an action.** A fresh response cannot establish what
  the original model received or why it acted. An operator can consider a
  separate, authorized experiment on a copy. Read
  `use_skill(skill_name="doctoring-evener", doc="references/session-interrogation.md")`
  before recommending one.

## A harness will not start

For an installed Pi profile with full MCP mode, both `doctor_evener` and
the CLI can run `pi --version` in a temporary directory that Evener
removes afterward. This leaves saved session records alone. Check that
the executable is trusted before requesting the report.

Use `doctor_evener` with `{"command":"harnesses","harness":"codex"}`
for one profile. Omit `harness` to list all. Check registration,
current launch readiness, and the time and directory of the last
failure separately. A stale failure cannot block launch. The
comparison uses the tool process's environment. It can differ
from the hub service and the user's shell.

The saved failure summary includes paths. Current registry and Pi
probe errors can quote settings or program output. Keep those
details private. The full report can include
harness output and secrets. Ask the operator to inspect
`evener doctor harnesses --harness codex` privately on the host.
Match the service account, home directory and `XDG_STATE_HOME`,
then verify the state root in the report.
A missing record can mean the host refused a launch before any
harness ran. Check the action that failed.

`evener harness check codex` runs the executable with the caller's
environment and skips hub sandbox admission. Use it only when
authorized to open a live session. It leaves the host's failure
record alone. A successful check cannot establish model access or
confirm what happened to an earlier launch.

## The Finding contract (in brief)

Before emitting a Finding, load
`use_skill(skill_name="doctoring-evener", doc="references/finding-contract.md")`.
Give it a stable `signature`, `severity`, `category`, `title`, `description`,
`evidence`, and `suggestedFix`. Use `evidence.doctorCommand` for a runnable
CLI reproduction. Leave it empty if no affected session has a safe,
unambiguous selector. Check `sessionLocations` and `totalSessionRefs`
for identities and counts missing from `sessionRefs`.

## When to pull each reference

- "What is on disk / what does this field mean?" → **`use_skill(skill_name="doctoring-evener", doc="references/data-model.md")`** (ALWAYS, before reading any artifact)
- "I see weird behavior X — what is it?" → `use_skill(skill_name="doctoring-evener", doc="references/failure-modes.md")`
- "I'm about to emit a finding" → `use_skill(skill_name="doctoring-evener", doc="references/finding-contract.md")`
- "I'm writing or registering a runbook" → `use_skill(skill_name="doctoring-evener", doc="references/writing-runbooks.md")`
- "I want to repair a runbook, a doctor tool, or a core skill" → **`use_skill(skill_name="doctoring-evener", doc="references/repair-guardrails.md")`** (ALWAYS, before any repair)
- "The transcript shows WHAT the model chose, but not WHY — or whether an affordance ever reached it through the provider gateway" → **`use_skill(skill_name="doctoring-evener", doc="references/session-interrogation.md")`** (operator only, on a copy)

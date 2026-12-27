# The Finding contract

Report a confirmed problem that someone can act on. A healthy run
emits zero findings. Explain missing evidence, incomplete checks,
and normal behavior separately. Read `references/repair-guardrails.md`
before proposing a repair.

## Read an audit

`doctor_evener` with `command: "audit"` returns the same structured
report as `evener doctor audit --json`. The driver reports threshold
matches immediately. Finish the `manual` steps and inspect the affected
sessions before explaining the cause. Report false alarms as such.
Check `sessions_checked` and `unreadable` even if `findings` is empty.
Empty lists in CLI JSON can be `null`.

The tool can clip the start of a report longer than 600,000 characters.
If it reports truncation, rerun with smaller lists of selectors or ask
the operator for the CLI JSON on the same state root. Do not infer
coverage or the absence of findings from a partial result.

## Report a finding

Use all seven fields. The example illustrates one recorded runaway
drop. Replace the sample identifiers with the actual ones.

```json
{
  "signature": "watch_runaway:035LpJGZLfkCGj8xJFd48t:watch_035LpJGZRi9HnwUCURj6JY",
  "severity": "high",
  "category": "watch_runaway",
  "title": "Watch reached the self-influence limit",
  "description": "The runtime dropped delivery wd_035LpJGZRj6oyrEdKJA9WA as runaway. The watch reached depth 8 and recorded one runaway drop. Check which responses fed the watch again.",
  "evidence": {
    "sessionRefs": ["035LpJGZLfkCGj8xJFd48t"],
    "watchIds": ["watch_035LpJGZRi9HnwUCURj6JY"],
    "deliveryIds": ["wd_035LpJGZRj6oyrEdKJA9WA"],
    "doctorCommand": "evener doctor watches 035LpJGZLfkCGj8xJFd48t --self-loops --json"
  },
  "suggestedFix": { "type": "diagnosis" }
}
```

- Give the finding a short `title`. State what happened and why it
  matters in `description`. Choose `low`, `medium`, or `high` severity.
- Use `category` for the kind of problem and `signature` to group
  occurrences. Consumers should read those fields directly.
- Include `evidence.doctorCommand` even when empty. Use `sessionRefs`,
  `watchIds`, `deliveryIds`, `transcriptTurns`, and `logSnippets` only
  where relevant. Redact credentials, private prompts, and sensitive
  output from the entire report.
- Set `suggestedFix.type`. Add `fileHint` and `symbolHint` inside
  `suggestedFix` if they help locate the problem.

| Route | What to propose |
| --- | --- |
| `diagnosis` | Report the cause or next check. Use this for defects in Evener itself. |
| `runbook` | Add or improve an audit. |
| `skill` | Review a change to the persona, skill, or doctor tools. |

A route grants no authority to edit the product or the saved records.

## Choose a category

The parser requires a nonempty category. Reuse a name when the same
investigation applies.

- The bundled checks use `error_loop`, `timeout`, `stale_notification`,
  `truncation`, and `assistant_fabrication`.
- Manual checks use `watch_runaway`, `dropped_delivery`, and
  `stuck_processing`. Reserve `legacy_state` for `legacy_delegate_state`
  or `legacy_delegate_watch_state` in `jobs.failures[].code`.
- Other diagnostic categories include `validation`, `policy_denied`,
  `unavailable`, `cancellation`, `provider_error`, `hook_blocked`,
  `hook_failed`, `transcript_unavailable`, `provenance_gap`, and
  `orphaned_runtime`. A missing record alone cannot prove a failure.

## Group repeated observations

For a manual finding, use the runbook's signature. A single defect
can use `shape:sessionID:watchID` or `shape:sessionID:turn`. For a
recurring issue, pick a stable interval, such as an ISO week. Combine
the evidence for repeated observations of the same problem and route.

The batch driver groups by the full signature within one invocation.
It joins the runbook name, category, normalized title, and ISO week of
the audit, for example
`error-loop:error_loop:runtime-loop-detector-fired:2026-W25`.
The route and severity are outside the key. The driver does not
remember earlier runs. Two threshold matches with different signatures
can describe one incident.

## Reproduce a batch finding

Check the corresponding `summary` row for the distinct session count.
The driver counts each project and session ID pair once per signature.

- `sessionRefs` holds up to 200 distinct handles. A legacy project may
  have only a bare ID. Two legacy projects can share one bare ID. If
  that ID also names a session in a canonical project, the driver omits
  the ambiguous bare ID. Never guess which session a bare ID denotes.
- `totalSessionRefs` gives the full count when the list falls short,
  including omissions and duplicate handles. Otherwise the field is
  absent.
- `doctorCommand` selects up to 200 affected sessions. It can include
  qualified legacy selectors absent from `sessionRefs`. Review the
  command before use. Restore the original `--state-dir` if needed
  and add `--json` for structured output. A rerun can produce other
  findings too.
- If a project name cannot safely enter the command and the bare ID is
  ambiguous, the driver omits that session from the command and handle
  list. `sessionLocations` gives its `bucket` and `sessionId` when space
  permits. The description and location list use the slots left after
  reproducible selectors take priority in a shared budget of 200.
- An empty `doctorCommand` means none of the affected sessions could
  enter the command. The finding remains valid. Use the locations to
  identify the records and describe what you could not reproduce.

# Write a doctor runbook

A runbook answers one question about saved sessions. Start with
`runbooks/observer-self-loop.md` for a manual inspection or
`runbooks/error-loop.md` for automatic checks followed by review.

## Run a bundled check

Read the corresponding `runbooks/<name>.md` through `use_skill`.
Call `doctor_evener` with the following arguments for a one-day sweep.

```json
{"command":"audit","runbook":"error-loop","since":"24h"}
```

For a known set of sessions, replace `since` with `sessions`, a
comma-separated string of selectors with no extra spaces. Use
`state_dir` if the records live under a different state directory.
Review `sessions_checked`, `unreadable`, `findings`, and `manual`.
The command runs the threshold checks. Perform the manual steps
yourself. Read `references/finding-contract.md`
before reporting.

## Author three sections

Create `runbooks/<name>.md` in the bundled skill. Use a short name
such as `error-loop`. The CLI and tool read the copy embedded at
build time. Pass the name without a path or `.md`. Rebuild Evener to
exercise changes. A local skill override cannot register an audit.

1. **HEALTHY** names the healthy signal and explains what can resemble
   a failure. A healthy example must produce zero findings.
2. **INSPECT** gives the `doctor_evener` arguments and the equivalent
   CLI commands. Take IDs from the target, check its actual settings,
   and keep saved records unchanged. Inspect journals through the
   readers. Do not start sessions or contact providers.
3. **CLASSIFY** separates threshold matches from questions that
   require judgment. For manual findings, specify the evidence,
   severity, category, signature, and route. Explain what to do when
   the evidence is incomplete.

Use `## CLASSIFY` on its own line. End the section with another
second-level heading. Put each manual instruction in a `- ` bullet.
Indent continuation lines. Even a nested dash starts another step.
A blank line or fence ends a continuation. Ordinary paragraphs and
numbered lists do not become steps.

## Add automatic checks

Inside CLASSIFY, put a nonempty `audit` list in a triple-backtick
fence. Here are two independent checks.

```yaml
audit:
  - title: "Run-timeout jobs wasting budget"
    severity: high
    category: timeout
    metric: jobs.run_timeout
    op: ">="
    value: 5
  - title: "Long identical-error tool-call run"
    severity: medium
    category: error_loop
    all:
      - metric: longest_identical_run.all_errors
        op: "=="
        value: true
      - metric: longest_identical_run.length
        op: ">="
        value: 3
```

- Give each check a `title`, `severity` (`low`, `medium`, or `high`),
  and `category`. Optional `suggested_fix` accepts `diagnosis` (default),
  `runbook`, or `skill`.
- Keep titles distinct within a category even after normalization.
  Doctor lowercases titles, keeps ASCII letters and digits, and joins
  runs with hyphens. `Too slow` and `Too-slow!` pass the duplicate
  title check but produce the same signature.
- Use one `metric`, `op`, and `value` or a nonempty `all` list. Every
  clause in `all` must pass. Numbers support `>=`, `>`, `<=`, `<`, `==`,
  and `!=`. Strings and booleans support only `==` and `!=`.
- Verify that the driver loaded every check. It reads all recognized
  audit fences and rejects any outside CLASSIFY. A fence that cannot
  decode as YAML in the expected shape can disappear silently if
  another check or manual step remains. A runbook with neither fails.

## Choose a metric

These names belong to the audit parser. Some differ from the fields
in `transcript` with `health: true`.

| Metric | What Doctor reads |
| --- | --- |
| `jobs.<reason>` | Terminal jobs in `jobs.by_terminal_reason` for that reason |
| `jobs.zero_output_terminal` | All terminal jobs with zero recorded output bytes |
| `longest_identical_run.length`, `.tool`, `.all_errors` (alias `.errors`) | Length, tool name, and error flag of the earliest longest run |
| `truncation_warnings` | Results containing a truncation marker |
| `steering.<kind>` | Recorded steering turns of that kind, including `unknown` for a missing kind |
| `stale_notifications` | Notification steering after the last qualifying terminal reply |
| `user_corrections` | All user input and steering after that reply, including notifications |
| `assistant_fabrications` | Assistant turns with suspected fabricated input or raw tool markup |
| `assistant_fabrications.<kind>` | Count for `harness_envelope` or `tool_markup` |
| `tool_calls.<tool>` | Direct recorded requests. Nested calls have separate health fields outside this metric set. |
| `tool_errors.<tool>.<class>` | Error results classified by text as `schema-rejection`, `not-found`, `denied`, `timeout`, or `other` |
| `apilog.calls`, `.empties`, `.errors`, `.avg_latency_ms` | API log totals, including integer mean latency in milliseconds |
| `apilog.recorded_empty`, `.retry_storm_groups`, `.unsettled_groups`, `.refusals` | Successful attempts recorded as empty, groups with at least three attempts, groups lacking settlement, and refusals recorded in successful attempts even before settlement |
| `apilog.errors_by_class.<class>` | Errors grouped as `quota`, `permanent`, or `retryable` |

A missing map key reads as zero. Verify spelling against real output.
An unknown metric namespace fails at evaluation. An earlier false
condition in `all` can prevent evaluation of later clauses.

For tool counts an exact recorded name takes priority over an alias.
`tool_errors` splits the tool from the class at the first dot after
the prefix. Avoid that metric for tool names containing dots.

Only request API metrics when you need them. A missing log for a
totals check or a `not_recorded` health result can put the session in
`unreadable` and skip **all** its checks. A zero quota count means
no classified quota rejection. Older logs can conflate rate and quota
limits, and a mid-stream failure can land under `retryable`.

## Validate the runbook

Review `references/repair-guardrails.md` before changing an existing
runbook. Exercise each check against a known failure and a healthy
case. Check the signature, the number of affected sessions, the
manual steps, and the unreadable list. Confirm that a manual-only
runbook still gives the operator enough information to decide.

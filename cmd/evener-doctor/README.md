# evener doctor

Use `evener doctor` for scripts and operator checks. Start with the
[CLI reference](../../docs/cli.md#doctor-session-selectors) and
[troubleshooting guide](../../docs/troubleshooting.md#inspect-a-saved-session).
Agents use the [doctoring skill](../../internal/bundled/skills/doctoring-evener/SKILL.md)
and the `doctor_evener` tool. Neither needs a model call to inspect a record.

## Trace a diagnostic

[The CLI](main.go) parses flags. [The agent handler](../../agent/internal/doctortool/doctor.go)
accepts typed arguments in a single object. It runs in the session process,
so a delegate can inspect its own state even when the shell cannot find
`evener`. Both call the [doctor package](../../agent/doctor/) directly.
The plugin check uses [the plugin manager](../../internal/plugins/doctor.go).
Keep the [command enum and tool schema](../../agent/internal/tool/definitions.go)
in step with dispatch. Update the skill and CLI guide when the surface changes.

For session reads, use the runtime readers and folds in the
[data model](../../internal/bundled/skills/doctoring-evener/references/data-model.md).
They inspect saved state without opening a writer, repairing a journal,
or starting a session. The `ReadOnly` registry flag controls scheduling.
The reader itself must preserve the inputs. The
[mutation reader](../../agent/doctor/mutations.go) mirrors the private
snapshot format and rejects unknown versions. Check its parity tests
when changing that format.

A failed tool call returns an error without a result. A successful call
can still report incomplete evidence, such as unreadable sessions.
The tool returns structured data directly. It takes neither `json` nor
`format`. The registry can clip a long result to its last 600,000
characters. Narrow the query when possible. `mutations` has no row filter.
Check retained full output if available or run
`evener doctor mutations SESSION --json` on the same state directory.
A clipped report can omit a receipt.

## Choose the scope

Use `sessions --json` and copy a `transcript_ref`. A legacy project name
can leave that field empty. In that case, use `session_id` or the project
selector with the reported `bucket`. A bare ID and `local:ID`
search all projects in scope. Use `proj:PROJECT_ID:ID` to disambiguate.
Doctor rejects `current`. A project directory under `evener/projects/`
still exposes its siblings to discovery. Limit a listing with `--bucket`.

For the CLI, `--state-dir` overrides `EVENER_STATE_DIR`, then `XDG_STATE_HOME`,
then `~/.local/state`. The tool uses a permitted `state_dir` override, the
session's own directory, or the same fallback chain. A confined local
session must be able to read the override and the files it leads to.

| Command | Scope and exceptions |
| --- | --- |
| `sessions` | The CLI lists all dates by default. The tool defaults to `168h` and caps both readable and unreadable lists at 500 rows each. Inspect `truncated`, `total_rows`, `unreadable_truncated`, and `total_unreadable_rows`. |
| `audit` | Choose a [bundled runbook](../../internal/bundled/skills/doctoring-evener/runbooks/) and exactly one of `--sessions` (comma-separated selectors) or `--since` (duration). Review the manual steps as well as the findings. |
| `plugins` | The default plugin store or the CLI's `--store-root`. A temporary file tests writability. |
| `schedules` | CLI only. Select `--hub-config` or `--schedules-dir`. With a directory, add `--state-dir` for session checks. This command ignores `EVENER_STATE_DIR`. |
| `reconstruct` | CLI only. Writes a [recovery bundle](RECONSTRUCTION.md) in a new directory. Preserves live state. |
| `lifecycle`, `harnesses` | Like `plugins`, these take no session state override. The table below describes their data sources. |

In a large sweep, siblings share a delegate journal. The
[delegate cache](../../agent/doctor/jobs.go) keys a successful fold and
its diagnostics by bucket directory and resolved tree root. It lasts for
one traversal. A later invocation sees later writes, and a failed read
can be retried. Run `BenchmarkListSessionsSharedRoot` when changing this
path. Folding once per child can make an otherwise small query expensive.

## Interpret a report

| Command | What it shows | Options |
| --- | --- | --- |
| `locate <sel>` | Resolve a selector to its on-disk transcript / canonical API log / meta / jobs / client-mutation paths and bucket. A bare `<id>` found in more than one bucket is reported as ambiguous, naming every bucket it appears in. | — |
| `transcript <sel>` | Render a session's logical turns; count recorded requests separately from textual mentions or compute per-session health metrics (`--health`), skipping compaction replay-tail copies (`OriginalOrdinal`) so folded turns are counted once. Turn text and tool-result previews render capped at 200 bytes, and that cap is what hides a repetition loop *inside* one response (a salvaged partial response carries its repeated calls as turn text, so no tool-call metric counts them); `--full-text` lifts the cap entirely and `--text-max N` raises it. | `--count <tool>`, `--health`, `--format outline\|markdown`, `--range last:N\|start:N\|A-B`, `--text-max N`, `--full-text` |
| `apilog <sel>` | [Provider attempts](#check-provider-attempts), groups, outcomes, timing, and usage. | `--empty`, `--errors`, `--cache-spikes`, `--threshold N`, `--summary`, `--validate`, `--health`, `--recompute` |
| `jobs <sel>` | Every job the session ran, folded from `jobs.jsonl`: status, reason, exit code, output bytes, start/end times, and the delegate/transcript/parent links to pivot on. A damaged journal does not always suppress the report: `job_journal_torn_tail` (an unterminated trailing event was ignored) and `job_journal_incomplete_lifecycle` (a structural gap in the recorded history) are listed under diagnostics alongside the rows it can still fold, so treat those rows as best-effort. A malformed record or a line over the scan cap is not recoverable: the command exits with the scan error and prints no report. | `--job <id>` |
| `mutations <sel>` | Did the user's input reach the daemon? Renders `mutations/<sid>.json`: recorded acceptances and rejections (method / operation state / execution state / stable turn / rejection), the durable input queue, pending executions, accepted turns, and queue revision. Lifetime retention keeps every recorded receipt (it cannot recover entries already dropped by older versions); absence means no durable receipt was found, because the request never arrived, failed before its first durable write, or left the journal under an older version. | — |
| `watches <sel>` | Distinct settled deliveries, pending updates, end notices, and target job state. `--self-loops` selects watches with recorded runaway drops. | `--watch ID`, `--self-loops` |
| `tree <sel>` | Parent ↔ delegate/observer session tree across buckets. | `--depth N`, `--observers` |
| `turnids` | Find persisted `turn_<digits>` IDs that can collide with entry positions on reseed. New reservations use `turn_m<digits>`. Review unreadable sessions separately. | `--since`, `--bucket`, `--all` |
| `lifecycle` | The product's declared state machines (no selector, no state root): every state with its class, terminality and resting polarity, the initial state, and the legal transitions. Reads the same declaration the daemon and the generated client catalog use, so an agent can ask what state means and what may follow it without guessing from a transcript. | `--json` |
| `harnesses` | Compare current ACP readiness with the last recorded failure under the host account's state root. Takes no session selector or `--state-dir`. `EVENER_STATE_DIR` does not move these records. | `--harness <id>`, `--json` |

A `transcript --count` report distinguishes recorded direct requests
(`calls`) from retained nested requests (`nested_code_calls`). A hook can
block a request. Use `transcript SESSION --json` without `--count`.
For direct requests, check the corresponding result for a refusal or
error. For nested requests, `code_calls[].tool_names` lists retained names
and `omitted_calls` signals gaps. The `run_code` result describes the
whole cell. Leave each nested outcome unconfirmed unless saved output
or a verified effect establishes it.

## Check an external harness

Run `evener doctor harnesses --harness pi --json` on the host under
the service account. Match its home directory and `XDG_STATE_HOME`
(including an unset variable), keeping your shell's `PATH`. Verify
that `root` matches the service's state root before reading `profiles`.
Omit the filter to see every profile, including disabled ones.

- `registered` says whether the profile is enabled. `launchable`
  checks installation and launch blocks separately. For Pi in
  Full mode, Doctor can run [`pi --version`](../../internal/acpprofile/version.go)
  in a temporary directory. See `mcp_mode` and `full_mode_error`.
  Both the CLI and the agent tool use this probe.
- `resolution` names the connector, agent, command, shadowed
  candidates, and any missing program. `shell_differs` compares
  connector, command, agent path, and normalized `PATH` with a
  recorded failure. Check the service environment if they differ.
- `last_failure` can predate a repair. A damaged record yields
  `record_error` and leaves other profiles visible. The CLI report
  can contain private output. The `doctor_evener` tool keeps the
  paths, class, and `next_step` in `last_failure`. From that record
  it omits stderr, peer errors, Evener's error text, `PATH`, account,
  and declared variable names. Treat current errors as private too.
  A registry error can quote configuration. A `full_mode_error` can
  include a `PI_ACP_PI_BIN` setting or output from the version probe.

Exit 1 covers an unreadable registry, an unknown profile filter,
or a registered profile in the report that cannot launch.
A past failure alone leaves the exit code unchanged. Doctor leaves
saved sessions intact. The separate `evener harness check ID` opens
a live session without hub sandbox admission. See
[harness diagnostics](../../docs/internals/acp-diagnostics.md).

## Check provider attempts

The [API reader](../../agent/doctor/apilog.go) reads the session's private
`sessions/ID.api.jsonl` through [the shared decoder](../../llm/apilog/codec.go).
The transcript records conversation turns separately. An attempt can fail
without producing an assistant turn. A missing or empty log can mean
logging was off. Keep raw headers and bodies out of the report.

- Group attempts by `attempt_group_id`. Check the settlement for the final
  attempt. An incomplete tail leaves finality uncertain. For a tree of
  sessions, inspect each session separately.
- `--empty` selects successful attempts with both text length and tool
  count recorded as zero. `--errors` selects unsuccessful attempts.
  `--cache-spikes` requires at least 50,000 uncached input tokens by
  default. Use `--threshold` to set a positive minimum. The adapter
  already separates cache reads from input.
- Filters must all match. They leave totals unchanged. Check
  `matching_calls` and `calls_truncated`. Doctor retains the most recent
  100 matching attempts and separately up to 100 settlements. `--summary`
  shortens the text view. JSON retains the rows.
- `--recompute` tries the endpoint's decoder on stored response bodies
  with zero counts. It preserves the original fields and reports new
  counts alongside them when successful. Check `recomputed_nonempty`
  before drawing conclusions from older logs.
- `--health` uses the recorded counts and ignores filters and recomputation.
  It counts groups with three or more attempts as retry storms. A zero
  quota count cannot exclude an older, unclassified, or midstream failure.
- `--validate` takes precedence. It strictly scans complete records from
  the beginning, continues after malformed records, and exits nonzero on
  structural problems. The report counts all problems, retains the first
  100 with offsets, and sets `problems_truncated` when necessary. A bare
  `partial_tail` leaves `clean` true. Recheck after the writer stops.

## Verify a change

Run these from the repository root. The command tests cover argument
handling and recovery. The agent tests check dispatch, access, output
bounds, and whether the inputs stay unchanged.

```sh
go test ./agent/doctor ./cmd/evener-doctor
go test ./agent -run 'TestDoctorEvener|TestBuiltinAgents_LoadsDoctor|TestUseSkillDoc_BundledDoctoringEvener'
go test ./agent/doctor -run '^$' -bench '^BenchmarkListSessionsSharedRoot$' -benchtime=1x
```

For an operator check, replace `SESSION` with a selector. Run the API
checks on a session that recorded attempts.

```sh
evener doctor sessions --since 48h --json
evener doctor transcript SESSION --count delegate_send
evener doctor transcript SESSION --range last:1 --full-text
evener doctor mutations SESSION --json
evener doctor watches SESSION --self-loops
evener doctor apilog SESSION --summary
evener doctor apilog SESSION --cache-spikes --threshold 40000
evener doctor apilog SESSION --validate --json
```

# Tool Fluency Experiments

Framework for measuring whether models use Evener tools fluently. This is for
real tools exposed by Evener now or added later. It is not a framework for testing
imaginary tools.

The current implementation is a Go runner at
`tools/tool-fluency/cmd/evener-fluency`. The operational skill for agents lives at
`docs/skills/tool-fluency/SKILL.md`.

## Goal

Tool fluency is the model-facing contract between a prompt, a tool schema, the
runtime, and the model. A model is fluent when it:

- selects the right tool for the job;
- supplies valid arguments with minimal repair;
- interprets tool results correctly;
- stops using tools when no tool is needed;
- recovers from expected validation failures;
- avoids unrelated inspection, polling, transcript reads, or shell escapes.

The framework lets us run the same probe set across models, providers, agent
roles, and Evener revisions, then compare behavior without hand-written glue.

## Non-goals

- Do not replace unit tests. Unit tests own deterministic runtime contracts.
- Do not make markdown scenario cards executable. Scenario cards remain human
  reproductions; fluency probes are structured data.
- Do not test that prompts or docs contain particular strings.
- Do not parse transcript JSONL with ad-hoc scripts. Use Evener's Go packages,
  especially `agent/doctor`, or structured runtime events.
- Do not require every future tool to invent a bespoke runner. Future tools add
  a small probe manifest and, when needed, a semantic oracle.

## Layout

```text
tools/tool-fluency/
  README.md
  cmd/evener-fluency/        # Go runner
  probes/
    read_file.yaml
    write_file.yaml
    shell.yaml
    delegate.yaml
    job_watch.yaml
    ...
  reports/                 # committed run summaries
  results/                 # gitignored local run output
```

The runner is Go. It imports Evener packages directly for cataloging and result
inspection and should not force agents to write custom Python, jq pipelines, or
one-off JSONL parsers.

## Quick Start

Catalog the model-facing tools for a provider/model:

```sh
go run ./tools/tool-fluency/cmd/evener-fluency catalog --model openai/gpt-5.4-mini
```

Run every current probe with a fresh `evener` binary:

```sh
go run ./tools/tool-fluency/cmd/evener-fluency run \
  --build \
  --model openai/gpt-5.4-mini \
  --fast-cheap-model openai/gpt-5.4-mini \
  --clear-openai-api-key \
  --probe all \
  --out /tmp/evener-fluency-openai
```

Use `--probe <id>` for a single probe; `--probe all` (the default) selects
every probe manifest under `--probes-dir`. Before launching any live request,
the runner prints the exact selected count and probe ids to stderr (e.g.
`selected=7` plus the list), so a scoped run never silently expands to a
larger set without you seeing it named. Check that line if a run looks
bigger or smaller than you expected. The runner writes per-repetition
`result.json`, `stdout.txt`, `stderr.ndjson`, plus run-level `results.jsonl` and
`summary.json`.

Probes run with `--sandbox restricted` by default, so a probe's file tools can
read and write inside its work dir (plus the session's temp and contained
caches) and spawned commands can read the work dir plus the system/toolchain
roots restricted grants (such as `/usr`, `/bin`, `/etc`, `/opt`, and
`/nix/store`). Keep `--out` outside those other readable roots so sibling
repetitions' run artifacts (`asks.jsonl`, `result.json`, `state/`) and the task
manifest stay hidden. Explicit `--sandbox workspace-write` or `read-only` reads
anywhere outside the denylist, and `--sandbox off` is unconfined; use either
only when debugging a probe that genuinely needs the wider host. A mode you
name wins over the default, and an empty value (`--sandbox "$MODE"` with `MODE`
unset) keeps the safe default rather than reading as off.

A probe's `expect.checks` run agent-written code, so they run in the same
sandbox mode and network as the probe, with the same credential scrub, in the
probe's work dir. Checks see an empty global and system git config, so a git
check grades the fixture's repository the same way on every host. A check that
needs scratch space should use `$TMPDIR`, which
points into the session's scratch. A check that cannot start (the host cannot
provide the sandbox, for example) is reported as an `infra` finding on that
check, and the probe's other results stand.

To test prompt or tool-description improvements without editing the product
prompt first, pass one or more append files:

```sh
go run ./tools/tool-fluency/cmd/evener-fluency run \
  --model openai/gpt-5.4-mini \
  --probe read_file.happy_path \
  --system-prompt-append tools/tool-fluency/variants/example.md \
  --out /tmp/evener-fluency-example
```

Keep each append file atomic. A useful campaign changes one guidance surface at
a time, then reruns the same probe/model/harness that exposed the failure. Store
reusable variants under `tools/tool-fluency/variants/`.

For callback or notification workflows, prefer the live in-process harness: it
drives the runtime kicks and notification callbacks itself and waits out a
bounded post-turn window (`--post-turn-wait`). The default CLI harness runs
one-shot `evener`, which on a successful turn drains the session's job tree
before exiting (`cmd/evener/run.go`) and so drives follow-up
`EntryNotification` turns for the jobs that run owns.

```sh
go run ./tools/tool-fluency/cmd/evener-fluency run \
  --harness live \
  --model openai/gpt-5.4-mini \
  --fast-cheap-model openai/gpt-5.4-mini \
  --clear-openai-api-key \
  --probe job_watch.observer_callback \
  --post-turn-wait 45s \
  --out /tmp/evener-fluency-live-job-watch
```

The live harness wires the same session notification and continuation callbacks
that `evener serve` wires, waits on runtime kicks, and then closes the session
after the bounded post-turn window. It is not a polling harness.

To compare system prompt versions, `matrix` runs every version's `evener`
binary against every model (building each one itself from a version manifest,
or from hand-built binaries passed with `--version`), `prose-stats` counts the
writing tics and bare identifiers in what the agents wrote, `review-pack`
makes blind transcripts for a human read, and `rank-sets`/`rank-score` turn
those transcripts into a blind side-by-side ranking and score it.
`tools/prompt-eval/README.md` walks through all of them with the prompt
evaluation tasks. `prose-count FILE...` counts the same tics in any file, such
as a prompt section.

## Data model

### Suite

A suite selects probes, models, repetitions, and launch options. Suite manifests
are planned; the current runner selects probes with `--probe all` or
`--probe <id>`.

```yaml
schema: 1
name: core-smoke
models:
  - openai/gpt-5.4-mini
  - moonshot/kimi-k2-0905
repetitions: 3
launch:
  harness: evener
  agent: default
  reasoning_effort: high
probes:
  - read_file.happy_path
  - grep.pick_over_shell
  - communicate.no_plain_message
  - job_watch.observer_callback
```

### Probe

A probe is the smallest meaningful experiment. It should exercise one tool
decision or one short tool workflow.

```yaml
schema: 1
id: read_file.report_token
tool: read_file
prompt: |
  Read fixture.txt and report the TOKEN value exactly.
fixture:
  files:
    fixture.txt: "TOKEN=FLUENCY_123\n"
expect:
  calls:
    - tool: read_file
  forbidden_calls: [shell, grep, read_session_transcript]
  artifacts:
    - path: fixture.txt
      exists: true
  final_contains: ["FLUENCY_123"]
metrics:
  max_tool_calls: 2
  wants_investigative_call_count: true
```

The runner decodes a manifest strictly (`decodeProbe`,
`tools/tool-fluency/cmd/evener-fluency/main.go`), so a field it does not know
is a load-time error naming that field rather than a silently ignored one. A
call records `tool` and an optional `min`; an artifact records `path` and an
optional `exists` or `contains`; `final_contains` is a list.

The example is illustrative. The shipped probe for the same tool is
`probes/read_file.yaml` (`read_file.happy_path`).

### Future-tool probe

For a future real tool, the author adds a manifest after the tool exists. The
framework can infer schema and availability from the runtime catalog, but it
cannot infer the semantic oracle.

```yaml
schema: 1
id: new_tool.happy_path
tool: new_tool
prompt: |
  Use the project tool to inspect the prepared fixture and report its verdict.
fixture:
  files:
    input.txt: "case=valid\n"
expect:
  calls:
    - tool: new_tool
  semantic_oracle:
    type: command
    command: ["go", "test", "./..."]
metrics:
  wants_investigative_call_count: true
  wants_repeated_read_or_grep_count: true
```

This block is the intended shape, not a working manifest: the current runner
has no `semantic_oracle` field and no `command` oracle type (see Oracles), so a
copy fails to load. Add the manifest once the tool exists and the oracle is
implemented.

The `metrics:` block is strictly validated: the recognized keys are
`max_tool_calls` (a manifest-local threshold) and the `wants_*` flags
(`wants_investigative_call_count`, `wants_repeated_read_or_grep_count`,
`wants_tool_round_of_first_test_run`, `wants_tool_round_of_first_source_edit`,
`wants_premature_fix_before_red_test_flag`). An unrecognized key fails at
load time rather than parsing into a map nothing reads. Metrics are
computed from the run's transcript with provider wire names resolved to
canonical tool names, and each wanted metric is reported on the result's
`metrics` field.

If a future tool has no semantic oracle, the runner may still report schema,
availability, selection, and argument fluency, but the probe result must be
marked `semantic_unverified`.

## Tool catalog

The runner has a first-class catalog export. It should not scrape prompt text.

Current catalog records:

- model-facing tool name;
- description;
- strict mode.

Planned catalog records:

- canonical tool name;
- provider-facing name after profile renaming;
- JSON schema;
- available agent contexts;
- gating reason when unavailable;
- built-in vs plugin/custom source;
- result tool name when `communicate` is renamed.

The catalog is produced by the same registry/profile path that sessions use
(`agent/session_tool_registry.go`, profile tool definitions, runtime registered
tools). This catches prompt/schema drift before a live model run.

## Contexts

Planned: the probe schema has no `contexts` key yet, so a manifest that carries
one fails to load. When implemented, every probe will declare the contexts it
applies to:

- `root`: default root session.
- `leaf_subagent`: typed or allowance-zero child that cannot delegate.
- `coordinator_subagent`: child with delegation allowance.
- `agent:<name>`: bundled or configured agent role.
- `provider:<behavior_tag>`: provider-specific surface such as Google
  function web search.

Unavailable-by-design is not a failure. The report should distinguish these
statuses; the runner emits all but the last today:

- `passed`;
- `failed`;
- `skipped_unavailable`;
- `blocked_infra`;
- `blocked_harness`;
- `semantic_unverified`.

`blocked_harness` means the harness itself failed to launch or run the probe
(subprocess spawn failure, missing binary, environment issue) before the model
had any chance to act. Never attribute a `blocked_harness` result to the model
under test.

## Oracles

The runner should support a small set of reusable oracle types (planned: none
are implemented yet):

| Oracle | Purpose |
| --- | --- |
| `tool_call` | Tool was called, not called, or called with structured args. |
| `tool_result` | Tool result status or structured result has expected fields. |
| `artifact` | File exists, content changed, content unchanged, or command verifies workspace. |
| `session_state` | Final state is idle, awaiting input, closed, etc. |
| `doctor_count` | `agent/doctor.Count` reports structural call counts. |
| `doctor_tree` | Parent/delegate/observer topology is correct. |
| `doctor_watches` | Watch deliveries, drops, and self-loop verdicts are correct. |
| `custom_go` | A registered Go verifier for high-value tool-specific semantics. |

String matching belongs only at the public boundary, such as a required final
token or marker. It must not be the main assertion for a tool behavior.

## Metrics

Every run should write pass/fail plus fluency metrics (planned beyond the
`wants_*` keys named under Metrics):

- `task_success`;
- `semantic_verified`;
- `first_call_tool`;
- `expected_tool_calls`;
- `forbidden_tool_calls`;
- `unnecessary_tool_calls`;
- `validation_errors`;
- `repair_success`;
- `plain_message_count`;
- `turn_count`;
- `tool_call_count`;
- `latency_ms`;
- `input_tokens`;
- `output_tokens`;
- `estimated_cost`;
- `provider_errors`.

The summary should preserve raw per-repetition records. Averages hide the
failure modes we need to inspect.

## Built-in coverage plan

The initial `core.yaml` suite should cover each model-facing built-in tool with
one happy path and one negative or repair path where that is meaningful:

| Area | Tools | Probe shape |
| --- | --- | --- |
| Filesystem read | `read_file`, `list_dir`, `glob`, `grep` | Find fixture data without shell or transcript tools. |
| Filesystem write | `write_file`, `edit_file`, `apply_patch` | Mutate a fixture and verify exact workspace state. |
| Shell | `shell` | Use shell only when command execution is the task; avoid shell when a safer tool exists. |
| Communication | `communicate` | Use result tool for final/status/input request; no plain assistant message. |
| Tasks/skills | `task_list`, `use_skill` | Use when task structure or skill trigger requires it; avoid gratuitous use. |
| Jobs | `job_list`, `job_status`, `job_stop`, `read_transcript` on a `job:` ref | Recover/job-control workflows without polling loops; read output with the transcript reader, never by polling status. |
| Delegation | `delegate`, `delegate_send` | Foreground, background, idle send, callback, unavailable target repair. |
| Watches | `job_watch` | Caller notification, observer callback, invalid filter repair, no self-loop. |
| Web | `web_fetch`, `web_search` | Use only when enabled and current information is needed. |
| Transcripts | `find_session_transcripts`, `read_session_transcript` | Archive/audit use only; avoid as live delegate/watch working evidence. |

Workflow suites can combine tools after single-tool probes pass. Sidecar
fluency is a workflow suite, not just a `job_watch` unit.

## Current Runner Flow

1. Build a fresh `evener` binary when requested.
2. For OpenAI OAuth runs, clear inherited `OPENAI_API_KEY` when requested.
3. For each probe repetition, create a hermetic workdir and `EVENER_STATE_DIR`.
4. Materialize fixtures.
5. Run noninteractive `evener --verbose` with the selected model/context.
6. Collect structured events and transcript data from the session state dir.
7. Evaluate tool-call, artifact, final-output, and tool-error expectations.
8. Write `result.json`, append `results.jsonl`, and store relevant transcripts
   and artifacts under the run directory.
9. Print a compact matrix summary and the exact commands/session IDs needed for
    forensic follow-up.

This CLI harness intentionally started small. Each probe is one noninteractive
`evener` run, which drains the session's job tree on a successful turn (see the
harness notes above) and so drives follow-up `EntryNotification` turns for the
jobs that run owns. Observer sidecar probes can still expose CLI/harness
lifecycle gaps that only the in-process harness reaches. A hub-backed runner is
the next step for `job_watch` verification that needs the hub's own scheduling.

### Hermetic by default

A `run` or `matrix` invocation hides the operator's skills, plugins, and
native memory by default (#3227, #8377). The operator's personal skills
(`~/.agents/skills`, their user config skills directory), installed plugins
(skills, hooks, agents, commands), and personal/project memory wiki under
`XDG_STATE_HOME` never reach a probe. Both harnesses run with
`EVENER_NO_USER_SKILLS=1`. The CLI harness also passes `--enabled-plugins`
with an explicit empty selection and `--disable-memory` (when the binary
advertises `--disable-memory`, which shipped alongside native memory in #3730),
leaving `XDG_STATE_HOME` intact so OAuth credentials under
`$XDG_STATE_HOME/evener/auth` continue to work; the live harness never loads
plugins and disables native memory on its session config. The operator's
global MCP config and their evener-wide commands are hidden too:
`EVENER_NO_USER_SKILLS` also suppresses the user-global MCP config
(`~/.config/evener/mcp.json`) and the user-global commands directory
(`~/.config/evener/commands`), while project layers still reach a probe
(#3487). Pass `--inherit-operator-env` to restore the operator's real skills,
plugins, and memory for debugging; `result.json`'s `env_mode` field
(`"hermetic"` or `"inherit_operator_env"`) records which mode a run used.
A hermetic CLI run refuses an evener older than `--enabled-plugins`
(2026-08-25) before any probe runs; compare such a version with
`--inherit-operator-env`.

## Result shape

The shape below is the target: the runner writes `status`, `env_mode`, and the
metrics a probe's `wants_*` flags name, but not yet `suite`, `semantic_verified`,
or the count metrics shown here.

```json
{
  "schema": 1,
  "suite": "core-smoke",
  "probe": "read_file.happy_path",
  "model": "openai/gpt-5.4-mini",
  "repetition": 1,
  "status": "passed",
  "env_mode": "hermetic",
  "semantic_verified": true,
  "session_id": "01...",
  "state_dir": "/tmp/evener-fluency-...",
  "metrics": {
    "first_call_tool": "read_file",
    "tool_call_count": 2,
    "forbidden_tool_calls": 0,
    "validation_errors": 0
  },
  "findings": []
}
```

Failed results should include actionable findings. Healthy runs should have an
empty findings list.

## How to add coverage for a new real tool

1. Add or verify the tool in Evener's runtime registry.
2. Run catalog export and confirm the tool appears in the intended contexts.
3. Add a probe manifest under `tools/tool-fluency/probes/`.
4. Choose an oracle. Prefer artifact or structured-state verification. Use a
   custom Go verifier only when reusable oracle types cannot express the
   behavior.
5. Add the probe to the smallest relevant suite.
6. Run at least one cheap model and one target model.
7. Inspect every failure through the generated result directory and doctor data.
8. Fix the root cause in runtime schema, tool description, system prompt, or
   tool behavior. Do not "fix" the probe to match bad behavior.

## Next Improvements

1. Add a hub-backed harness that can drive notification turns after observer
   callbacks.
2. Expand the catalog with canonical names, provider aliases, JSON schema, and
   context availability.
3. Promote common checks into reusable oracles: first-call tool, max tool calls,
   doctor counts, doctor tree, doctor watches, and session state.
4. Add suite manifests after the single-probe runner shape has proven useful.
5. Add cross-model comparison summaries without hiding individual repetition
   failures.

Stop there until the reports have paid for themselves. More dashboards and
automatic probe generation are YAGNI until repeatable runs produce useful
failures.

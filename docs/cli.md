# CLI reference

Look up how to start Evener, run a task from the shell, resume a session, and what each command and flag does. Installed releases can lag these docs, so check `evener --version` and `evener --help`.

## The commands you'll run most

```sh
evener hub                                              # start the web app
evener --model provider/model "Explain this repository" # run one task in this directory
evener --resume-last "Continue and report what remains" # pick up your last session here
```

`evener hub` prints the address to open; see [Get started](getting-started.md). The one-task form prints the final answer on stdout and progress on stderr. `--resume-last` reuses that session's model.

## Run one task

From the repository you want Evener to work on, replacing `provider/model` with a model you have:

```sh
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox read-only --sandbox-net off \
  'Summarize this repository. Do not change files or start background services.'
```

**By default the sandbox is off and network access is on.** A prompt is not an access control. Review project instructions, hooks, plugins and MCP servers before you run unattended, in a disposable checkout with only the credentials the task needs. If the sandbox cannot be set up, the run fails; do not retry without it.

A new task needs `--model provider/model` or `EVENER_MODEL`; the flag wins. The web app's model choice does not apply. For scripts, see [Automate a task](automation.md).

### Input

Syntax: `evener [flags] [--] prompt...`. Put flags before the prompt; flag parsing stops at the first non-flag argument. Prompt arguments win over stdin. Without them, Evener reads piped stdin to the end. Use `--` before a prompt that starts with `-`. A first argument that matches a command name runs that command.

```sh
printf '%s\n' 'Explain the public API without modifying files.' |
  evener --model provider/model --timeout 2m --max-rounds 8 --sandbox read-only --sandbox-net off
```

Bare `evener` in a terminal lists the commands and exits 1. An empty piped prompt, with no resume or list option, prints usage and exits 1. Close your pipes: stdin is read before `--timeout` starts.

### Output and exits

| Channel or status | Meaning |
| --- | --- |
| stdout | The final answer and a newline, after background jobs finish and the session closes. Subcommands have their own output. |
| stderr | Progress, warnings and errors. With `--verbose`, events as NDJSON, mixed with some plain-text notices. |
| 0 | No error. This does not mean the result is correct. |
| 1 | Runtime or setup failure, empty input, or a failed subcommand. |
| 2 | Bad flags and some early option errors. Subcommands can use their own usage codes. |
| 128 + signal | A second SIGINT or SIGTERM forced the exit. The first asks for a clean stop. |

`hub`, `doctor`, `migrate` and `harness` return their own nonzero codes (`evener harness check` exits 1 when the check fails and 2 for a usage error). A failed one-shot run prints no final result; keep stderr and inspect the saved session before you retry.

`--output-schema` takes inline JSON Schema, not a filename. It replaces the schema of the result tool's `output` field, so validate stdout yourself. For delegate reports, see [Subagent runtime contracts](internals/subagent-runtime-contracts.md#delegate-report-preservation).

### Deadlines and background work

`--timeout` covers the whole run, including waiting for background jobs; `0` disables it. It cannot force-kill a stuck process. To do that from a supervisor, send SIGTERM, allow time for cleanup, then send it again. A forced exit can lose saved state and exports.

`--provider-idle-timeout` limits silence from the provider, not total time. `--max-rounds` limits tool rounds per input, not time or spend. Detached processes are not waited for; see [Job control](internals/job-control.md).

## Resume or inspect a saved session

```sh
evener --list-sessions
evener --resume SESSION_ID --timeout 2m 'Continue and report what remains.'
evener --resume-with SESSION_ID --timeout 2m 'Review the earlier findings independently.'
```

- `--resume` continues that session with its saved model unless you pass `--model`.
- `--resume-with` starts a new session with the old one as context.
- `--resume-last` continues the most recent session. Use IDs in scripts.

Without a prompt, a resumed session is told to continue where it left off. `--enabled-plugins` cannot be combined with `--resume` or `--resume-last`, and `--ask-responder` cannot be combined with any resume flag.

If you pass neither `--state-dir` nor `EVENER_STATE_DIR`, `--resume` searches this project first and then other projects. A session found elsewhere runs in its own recorded directory (or its worktree, if that still exists); `--dir` overrides the recorded directory. An ID saved in more than one project is refused, so choose one with `--state-dir`. `--resume-last` and `--resume-with` stay in the current project.

## Commands

Each command has its own flags: run `evener COMMAND --help`. The one-shot options below do not apply to them.

| Command | Use |
| --- | --- |
| `serve` | Run one session's HTTP/AppWire daemon. Default address: `127.0.0.1:9131`. See [`serve` options](#serve-options). |
| `hub` | Run the web app and route clients to sessions. Subcommands: `attach`, `endpoint`, `login-url`, `restart`. See [Evener hub](evener-hub.md). |
| `launch-check` | Validate a provider/model launch contract before starting work. |
| `models` | `list`, `inspect`, `refresh`: inspect the model registry. |
| `providers` | `list`, `probe`, `add`: inspect or author provider instances. A probe can contact a provider. |
| `openai` | `login`, `logout`, `status`: manage OpenAI OAuth credentials. |
| `github-copilot` | `login`, `logout`, `status`: manage GitHub Copilot subscription login. |
| `mcp` | `status`, `login`, `logout`: manage MCP server OAuth sign-in and stored credentials. |
| `harness` | `check <id> [--json]`: test that an ACP harness opens a session. See [External harnesses](external-harnesses.md). |
| `plugin` | Manage marketplaces and plugins. See [Plugins](plugins.md). |
| `doctor` | Read-only forensic inspection of sessions, jobs, watches, schedules, and harnesses. |
| `migrate` | Migrate stored user data. Back up state before a migration. |
| `upgrade` | Upgrade installed binaries. Review the target before changing a working installation. |
| `install` | Install on a remote macOS or Linux host over SSH. |

### `serve` options

`serve` takes most one-shot options, but not `--timeout` or `--ask-responder`. It adds `--addr`, `--run-dir`, `--app-replay-size` (default 1000), `--non-interactive`, `--model-fallback` (repeatable), `--daemon-idle-timeout` (default 0, never retire), `--acp-harness`, `--acp-config-option` (repeatable), `--agents-doc`, `--plugin-root` and `--manager`.

`--manager` starts the session as a [Manager](automation.md#manager-sessions). It is saved with the session and cannot be turned off.

On SIGTERM, a turn in progress is kept and resumes at the next start. An explicit Stop ends it as interrupted. To connect a client, see [Integrations](integrations.md).

## Upgrade binaries

```sh
evener upgrade            # latest release, or latest snapshot if you run a snapshot
evener upgrade release    # switch to the latest release
evener upgrade snapshot   # switch to the snapshot channel
evener upgrade vTAG       # a specific published tag
```

Put flags before the target. `evener upgrade -h` lists the install-path flags. Review the target before replacing a working installation.

## Doctor session selectors

`evener doctor` reads saved sessions without running a model. List them first:

```sh
evener doctor sessions --json
evener doctor locate SESSION_ID
evener doctor transcript SESSION_ID --format outline
evener doctor transcript SESSION_ID --range last:10
evener doctor jobs SESSION_ID
```

Replace `SESSION_ID` with an ID from `sessions`, or copy its full session ref.
`--since 120h` limits `sessions` to recent activity and skips reading older transcripts, so a corrupt transcript outside the window is not reported.

A selector takes one of these forms:

| Form | Resolution |
| --- | --- |
| `SESSION_ID` | Search all buckets under the selected state root. |
| `local:SESSION_ID` | Also search all buckets; it does not mean the current working directory. |
| `proj:PROJECT_ID:SESSION_ID` | Select one project bucket, resolving duplicate IDs across buckets. |

Copy `PROJECT_ID` from the `sessions` output; it is not a repository path. An empty selector and `current` are rejected. If a bare or `local:` ID is ambiguous, use the `proj:` form.

For example, after replacing both placeholders with discovered values:

```sh
evener doctor locate 'proj:PROJECT_ID:SESSION_ID'
evener doctor watches 'proj:PROJECT_ID:SESSION_ID' --json
evener doctor tree 'proj:PROJECT_ID:SESSION_ID'
```

Use `--state-dir PATH` for another state root. The default is `EVENER_STATE_DIR`, then `XDG_STATE_HOME`, then `~/.local/state`; use the same one for listing and reading. `sessions`, `turnids`, `audit`, `plugins`, `schedules`, `lifecycle` and `harnesses` take no session selector. Run `evener doctor SUBCOMMAND -h` for flags. Transcripts and API logs can contain secrets and private content; review them before you share.

### Doctor subcommands

| Subcommand | Reads |
| --- | --- |
| `locate` | Resolves a selector to its transcript, API log, meta, jobs, and mutation files. |
| `transcript` | Renders logical turns; `--count TOOL` counts structural calls, `--health` prints per-session metrics. |
| `apilog` | Provider attempts: tokens, latency, empties, errors, cache spikes; `--summary` and `--health` condense it, `--validate` scans integrity. |
| `jobs` | Every job the session ran, with status, reason, exit code, output bytes, and timings. |
| `mutations` | The client-mutation journal and durable input queue. |
| `watches` | Distinct deliveries, provenance, and breaker telemetry; `--self-loops` narrows to runaway fuses. |
| `tree` | Parent, delegate, and observer relationships across buckets; `--observers` and `--depth N` adjust the view. |
| `reconstruct` | Stages a lost transcript from an archive and surviving metadata without changing live state. |
| `sessions` | Enumerates sessions by last activity, for batch study. |
| `turnids` | Sweeps every session for reserved turn IDs minted inside the transcript's entry-index namespace. |
| `audit` | Runs a named runbook's checks over `--sessions` or `--since`, emitting deduplicated findings. |
| `plugins` | Plugin-store health: registry and disk drift, marketplace health, component validity, auto-upgrade sanity. |
| `schedules` | Scheduled-jobs health: next fire, overdue/stuck runs, missing/drifted sessions, TOML and state errors (`--hub-config` or `--schedules-dir` selects the schedule store; `--state-dir` selects the session lookup root; ignores `EVENER_STATE_DIR`; `--json`). |
| `lifecycle` | Declared runtime state machines: states, classes, terminality, and legal transitions (`--json`). |
| `harnesses` | ACP harness launch readiness and latest launch failure for the host state root (`--harness`, `--json`; takes no session selector or `--state-dir`; exits `1` if any registered profile cannot launch). |

User-facing recovery steps for the common cases are in
[Troubleshooting](troubleshooting.md#inspect-a-saved-session).

## One-shot options

Saved settings are covered in [Configuration](configuration.md).

| Option | Default | Meaning |
| --- | --- | --- |
| `--model` | unset | LLM model identifier (provider/model) |
| `--fast-cheap-model` | unset | auxiliary model for side calls (naming, summarization, web fetch); 'provider/model' may use a different provider than --model, or a bare 'model' for the active provider |
| `--vision-model` | session model | model that describes images: `off`, `provider/model` or a bare model |
| `--dir` | current directory | working directory |
| `--system-prompt` | unset | file that replaces the persona part of the system prompt; tool documentation, global AGENTS.md and the skill list are still added |
| `--state-dir` | unset | override runtime state directory (computed from XDG directories) |
| `--disable-memory` | off | disable native memory for this session, including on resume |
| `--resume` | unset | resume a previous session by id, searching sibling project buckets when no explicit state directory is set |
| `--resume-with` | unset | start a new prompt using a previous session's id as context |
| `--resume-last` | off | resume the most recent session |
| `--list-sessions` | off | list saved sessions and exit |
| `--max-rounds` | unlimited | max tool rounds per input; `0` or `-1` is unlimited |
| `--max-subagent-depth` | `2` | max delegate nesting; `0` disables delegates. A resumed session keeps its saved depth |
| `--max-concurrent-delegates` | `50` | max delegate turns running at once per session tree; `0` also means the default |
| `--max-retained-terminal` | `2048` | max finished delegate records kept per session; `0` also means the default |
| `--share-task-store` | off | share task list between parent and child sessions |
| `--result-tool-name` | `communicate` | override the result tool name |
| `--reasoning-effort` | unset | reasoning effort level: minimal\|low\|medium\|high\|xhigh\|max\|none |
| `--export-atif` | unset | export ATIF v1.7 trajectory to this path on session close |
| `--export-atif-provider-handles` | `redacted` | ATIF provider handle export mode: redacted\|raw-local |
| `--context-strategy` | `compact` | context management strategy: compact\|session-log\|ooda |
| `--compact-at-percent` | `90` | context-window percent at which automatic compaction starts, 20 to 100. A resumed session keeps its saved value |
| `--output-schema` | unset | inline JSON Schema document applied to the communicate tool's output field (replaces the default schema) |
| `--verbose` | off | emit NDJSON events to stderr |
| `--agent` | `default` | agent persona name: `default`, `explorer`, or another available agent name |
| `--skills-dir` | unset | extra skill directory (repeatable) |
| `--mcp` | unset | MCP server spec (repeatable, format: name:command args...) |
| `--mcp-config` | unset | path to .mcp.json file (repeatable) |
| `--plugin-dir` | unset | plugin directory (repeatable) |
| `--enabled-plugins` | unset | comma-separated plugin names to enable (empty selects none) |
| `--no-default-marketplaces` | off | do not seed the default plugin marketplaces on first run |
| `--system-prompt-as-user` | off | deliver system prompt as first user message instead of system instructions |
| `--provider-idle-timeout` | `10m` | Provider response-byte idle duration; no limit on total request time |
| `--openai-responses-continuation` | `off` | OpenAI Responses continuation mode: off\|auto |
| `--cpu-profile` | unset | write CPU profile to this file path |
| `--trace` | unset | write execution trace to this file path |
| `--system-prompt-append` | unset | path to append to system prompt file (repeatable) |
| `--sandbox` | `off` | `off`, `read-only`, `workspace-write` or `restricted` |
| `--sandbox-net` | `on` | network access for sandboxed tools, `on` or `off`; applies only with a sandbox |
| `--commit-provenance` | `coauthor` | record Evener session details in commit messages the model writes: `coauthor` or `off` |
| `--api-log` | `off` | durable API request logging on\|off (`on` records every provider request and response to `<state-dir>/sessions/<id>.api.jsonl`) |
| `--preload-tool` | unset | extra tool name to preload in full at session start (repeatable) |
| `--code-mode` | off | enable sandboxed `run_code` JavaScript workspace execution (see [Code mode](code-mode.md)) |
| `--tool-mode` | `hybrid` | tool surface mode for code mode: `hybrid`\|`code_mode_only`\|`direct`; `code_mode_only` enables `--code-mode` |
| `--code-llm-model` | unset | default model for `run_code` `llm.query`/`llm.map` calls (`provider/model` or bare `model`) |
| `--timeout` | `0` | overall run timeout; `0` or unset disables it |
| `--ask-responder` | unset | shell command that answers the agent's questions (see below) |

`--ask-responder` runs through `sh -c`, gets the questions as JSON on stdin and replies on stdout, up to three times per input. It sees your questions and can leak them: validate its input, protect secrets and have it fail when it cannot answer. Do not use a script that approves everything.

The self-compaction reminder fires at 75% of the context window, or 5 points below a lower `--compact-at-percent`; a model-written summary is the fallback at 95%, or at a higher trigger.

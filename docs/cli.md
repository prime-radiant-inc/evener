# CLI reference

How to run Evener from the shell, and what each command and flag does. Installed releases can lag these docs, so check `evener --version` and `evener --help`.

## The commands you'll run most

```sh
evener hub                                              # start the web app
evener --model provider/model "Explain this repository" # run one task in this directory
evener --resume-last "Continue and report what remains" # pick up your last session here
```

`evener hub` prints the address to open; see [Your first task](getting-started.md). `--resume-last` reuses that session's model.

## Run one task

```sh
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox read-only --sandbox-net off \
  'Summarize this repository. Do not change files or start background services.'
```

**By default the sandbox is off and network access is on.** A prompt is not an access control. Before an unattended run, review project instructions, hooks, plugins and MCP servers, and use a disposable checkout with only the credentials the task needs. If the sandbox can't be set up, the run fails. Don't retry without it.

A new task needs `--model provider/model` or `EVENER_MODEL`; the flag wins. The web app's model choice doesn't apply. For scripts, see [Scripts, CI and Managers](automation.md).

### Input

Syntax: `evener [flags] [--] prompt...`

- Put flags before the prompt. Flag parsing stops at the first non-flag argument.
- Use `--` before a prompt that starts with `-`. A first argument that matches a command name runs that command.
- Prompt arguments win over stdin. Without them, Evener reads piped stdin to the end, before `--timeout` starts, so close your pipes.

```sh
printf '%s\n' 'Explain the public API without modifying files.' |
  evener --model provider/model --timeout 2m --sandbox read-only --sandbox-net off
```

Bare `evener` in a terminal lists the commands and exits 1. An empty piped prompt, with no resume or list option, prints usage and exits 1.

### Output and exits

| Channel or status | Meaning |
| --- | --- |
| stdout | The final answer and a newline, after Evener finishes waiting and closes the session. Subcommands have their own output. |
| stderr | Progress, warnings and errors. With `--verbose`, events as NDJSON, mixed with some plain-text notices. |
| 0 | No error. This doesn't mean the result is correct. |
| 1 | Runtime or setup failure, empty input, or a failed subcommand. |
| 2 | Bad flags and some early option errors. |
| 128 + signal | A second SIGINT or SIGTERM forced the exit. The first asks for a clean stop. |

`hub`, `doctor`, `migrate` and `harness` return their own nonzero codes. A failed one-shot run prints no final result; keep stderr and inspect the saved session before you retry.

`--output-schema` takes a self-contained JSON Schema object inline.
A nonempty schema replaces the result tool's `output` schema. Define
each field inline. External references can fail, and even `#/$defs/…`
can resolve against the enclosing tool schema. A compile failure
can leave the tool with its default fields and lose a decision
requirement. Check the returned fields before acting. To keep custom
fields on stdout, put them inside `data`. See
[Get structured output](automation.md#get-structured-output).

`--result-tool-name respond` names a new session's result tool
`respond`. Choose an unused name of up to 64 ASCII letters, digits,
and underscores, starting with a letter. Avoid the `memory_` prefix
and provider or built-in tool names, even for disabled tools. For
example, `run_code` can hide the result tool or give it the wrong
schema. A resumed session keeps its saved tool name.

### Deadlines and background work

Wait for Evener to exit before you use the result. A job can
finish after the agent answers. Evener can give the agent another
turn and print the updated answer. To make a test result part of
the answer, ask the agent to watch the job through completion and
report its exit code. Exit stops remaining managed jobs.

`--timeout` covers the whole run, including that wait. Set it to
`0` to disable it. It can't force-kill a stuck process. A supervisor
can send SIGTERM, allow time for cleanup, then send a second SIGTERM
to force exit. A forced exit can lose saved state and exports.

`--provider-idle-timeout` limits silence from the provider, not total time. `--max-rounds` limits tool rounds per input, not time or spend. Detached processes aren't waited for. A one-shot run doesn't wait out a provider usage limit; it fails.

## Resume or inspect a saved session

```sh
evener --list-sessions
evener --resume SESSION_ID --timeout 2m 'Continue and report what remains.'
evener --resume-with SESSION_ID --timeout 2m 'Review the earlier findings independently.'
```

- `--resume` continues that session with its saved model unless you pass `--model`.
- `--resume-with` starts a new session with the old one as context.
- `--resume-last` continues the most recent session. Use IDs in scripts.

A `--resume-with` child inherits the saved sandbox, network policy, and
round limit. The flags `--sandbox`, `--sandbox-net`, and `--max-rounds`
cannot tighten those settings on restore. Start a fresh session if you
need different limits. Copying a transcript does not isolate the project.

Without a prompt, a resumed session is told to continue where it left off. `--enabled-plugins` can't be combined with `--resume` or `--resume-last`, and `--ask-responder` can't be combined with any resume flag.

Without `--state-dir` or `EVENER_STATE_DIR`, `--resume` searches this project first, then other projects. A session found elsewhere runs in its own recorded directory (or its worktree, if that still exists); `--dir` overrides it. An ID saved in more than one project is refused, so choose one with `--state-dir`. `--resume-last` and `--resume-with` stay in the current project.

## Commands

Each command has its own flags: run `evener COMMAND --help`. The one-shot options below don't apply.

| Command | Use |
| --- | --- |
| `serve` | Run one session's HTTP/AppWire daemon. Default address: `127.0.0.1:9131`; `--addr unix` serves on an owner-only socket in the run directory. |
| `hub` | Run the web app and route clients to sessions. Subcommands: `attach`, `endpoint`, `login-url`, `restart`. See [Run the hub](evener-hub.md). |
| `launch-check` | Validate a provider/model before starting work. |
| `models` | `list`, `inspect`, `refresh`: the model registry. |
| `providers` | `list`, `probe`, `add`: provider connections. A probe contacts the provider. |
| `openai` | `login`, `logout`, `status`: OpenAI sign-in. |
| `github-copilot` | `login`, `logout`, `status`: GitHub Copilot sign-in. |
| `mcp` | `status`, `login`, `logout`: MCP server sign-in and stored credentials. `trust`: review and approve this project's `.evener/mcp.json` and the MCP config files its launch settings name. |
| `harness` | `check <id> [--json]` opens and closes a live ACP session. Exits 1 if the check fails and 2 for a usage error. See [External harnesses](external-harnesses.md). |
| `plugin` | Manage marketplaces and plugins. See [Plugins](plugins.md). |
| `doctor` | Inspect saved work and host settings, or reconstruct history in a new directory. |
| `migrate` | Migrate stored user data. Back up state first. |
| `upgrade` | Upgrade installed binaries. |
| `install` | Install on a remote macOS or Linux host over SSH. |

### `serve` options

`serve` takes all one-shot options except `--resume-with`, `--list-sessions`, `--no-default-marketplaces`, `--timeout` and `--ask-responder`.

It adds `--addr`, `--run-dir`, `--app-replay-size` (default 1000), `--non-interactive`, `--model-fallback` (repeatable), `--daemon-idle-timeout` (default 0, never retire), `--project-mcp-config` (repeatable; an `--mcp-config` file that the project named, so it needs approval), `--acp-harness`, `--acp-config-option` (repeatable), `--agents-doc`, `--plugin-root`, `--manager`, `--project-manager`, `--session-spawning` and `--peer-messaging`.

`--manager` starts a [Global Manager](automation.md#manager-sessions). `--project-manager` implies `--manager` and limits supervision to ordinary sessions and schedules in the same Evener project, including on connected hosts. Both work with native Evener and full-mode ACP. The session keeps its original role and scope on resume.

`--session-spawning` allows a fresh native root session to [start independent sessions](automation.md#sessions-that-start-sessions). It is saved with the session and is not reapplied on resume. The [host default](configuration.md#session-spawning) is off.

`--peer-messaging` lets ordinary top-level sessions in native Evener and full-mode ACP list and message eligible sessions on their own hub and directly connected hubs. The hub passes its `peer_messaging` setting when it starts the session.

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
evener doctor transcript SESSION_ID --range last:10
```

Doctor discovers sessions from `.meta.json` files. It can list a damaged
metadata file under `unreadable`, but a transcript without metadata
won't appear. `--since 120h` skips reading older transcripts, so it can
also miss corruption outside the window.

A selector takes one of these forms:

| Form | Resolution |
| --- | --- |
| `SESSION_ID` | Search all projects under the selected state root. |
| `local:SESSION_ID` | The same. It doesn't mean the current directory. |
| `proj:PROJECT_ID:SESSION_ID` | One project, for an ID saved in several. |

In `sessions --json`, check both `sessions` and `unreadable`.
For a standalone `--state-dir DIR` with its own `sessions/`, use
the returned `local:SESSION_ID` or the bare ID. Pass the same
`--state-dir DIR` to every command. This root has no project ID.

For a project under `evener/projects/`, prefer `proj:PROJECT_ID:SESSION_ID`.
Copy the qualified `transcript_ref` when available. A legacy project
name can leave that field empty. A readable row supplies the project
ID in `bucket`. Unreadable rows omit it.
Inspect `error`. For each candidate, set `project_id` to its exact
directory name and run `evener doctor sessions --bucket "$project_id" --json`.
If neither array lists the session but you know the ID and the transcript
exists, use that ID or a qualified selector directly.

Set `session` to the selector and run `evener doctor locate "$session"`.
Check the project directory in the transcript path before reading.
The listing follows metadata. A bare ID finds the surviving transcript,
which can belong to a different project even when only one row lists
that ID. Quote the selector in the shell. An empty selector and `current` are rejected.
If the project directory name contains a backslash, even a quoted `proj:`
selector fails. Use a private copy of that project directory outside
`evener/projects/` with `--state-dir` and the bare session ID.

For session inspection, `--state-dir PATH` selects another state root. A project
folder under `evener/projects/` still includes its siblings in the search.
Use `sessions --bucket "$project_id"` to list one project. A scratch directory
outside that layout with its own `sessions/` works as a single project.

Use the same root for listing and reading. The default is `EVENER_STATE_DIR`, then `XDG_STATE_HOME`, then `~/.local/state`. `sessions`, `turnids`, `audit`, `plugins`, `schedules`, `lifecycle` and `harnesses` take no session selector. Run `evener doctor SUBCOMMAND -h` for flags. Transcripts and API logs can contain secrets; review them before you share.

### Doctor subcommands

| Subcommand | What it does |
| --- | --- |
| `locate` | Lists expected file paths. Check each file separately for availability. |
| `transcript` | Use `--format outline` for turns, `--count TOOL` for recorded requests, and `--health` for session metrics. Check results to confirm execution. |
| `apilog` | Summarizes [recorded provider attempts](troubleshooting.md#check-provider-attempts) with `--summary`, `--health` or `--validate`. |
| `jobs` | Every job the session ran, with status, exit code, output size and timings. |
| `mutations` | Shows [recorded requests and queued input](troubleshooting.md#check-a-missing-reply). |
| `watches` | Watch deliveries and their limits; `--self-loops` shows runaways only. |
| `tree` | Parent, delegate and observer sessions; `--observers`, `--depth N`. |
| `reconstruct` | [Stages history from an AgentsView archive](troubleshooting.md#a-transcript-is-gone). Takes a bare ID or `local:ID`, `--agentsview-db`, `--meta`, and `--output-dir`. Optional `--mutations` and `--json`. No `--state-dir`. |
| `sessions` | Sessions by last activity. |
| `turnids` | Every session, for turn IDs that collide with transcript entry numbers. |
| `audit` | A named runbook's checks over `--sessions` or `--since`. |
| `plugins` | Checks plugin health. Tests write access with a temporary file in the store. Use `--store-root` to select a store. |
| `schedules` | Scheduled jobs: next run, stuck runs, missing sessions, file errors. `--hub-config` or `--schedules-dir` picks the store, `--state-dir` where to find sessions; ignores `EVENER_STATE_DIR`; `--json`. |
| `lifecycle` | Evener's runtime states and legal transitions; `--json`. |
| `harnesses` | Shows launch readiness and the last failure. Use `--harness ID` and `--json`. Takes no `--state-dir`. Exits 1 if a registered profile cannot launch. |

For Pi in full MCP mode, `evener doctor harnesses` can run `pi --version`
in a temporary directory that Evener removes afterward. It leaves saved
sessions alone. Doctor checks the selected profiles under the host
account's state root. It can show a past failure even when the
harness is ready now. Review the report for private data before
sharing it.

`evener harness check ID` runs the harness in a temporary directory
using your shell's environment. It skips hub sandbox admission,
sends no prompt, and leaves the last failure record alone. With
`--json` a successful check prints `{"opened": true}`. On failure
look for a diagnostic on stdout and check stderr too. Configuration
or setup errors can leave stdout empty.

For recovery steps, see [Troubleshooting](troubleshooting.md#inspect-a-saved-session).

## One-shot options

These apply to this run only. For saved settings, see [Configuration](configuration.md).

| Option | Default | Meaning |
| --- | --- | --- |
| `--model` | unset | model, as `provider/model` |
| `--fast-cheap-model` | unset | model for side calls (naming, summarization, web fetch); `provider/model` or bare `model` |
| `--vision-model` | session model | model that describes images: `off`, `provider/model` or `model` |
| `--reasoning-effort` | unset | `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `none`, or any level the chosen model advertises |
| `--dir` | current directory | working directory |
| `--worktree-dir` | under the state root | create managed worktrees under `<dir>/<project id>` for an absolute path, or inside the main checkout for a relative path |
| `--timeout` | `0` | overall run timeout; `0` disables |
| `--max-rounds` | unlimited | tool rounds per input; `0` or `-1` is unlimited |
| `--sandbox` | `off` | `off`, `read-only`, `workspace-write` or `restricted` |
| `--sandbox-net` | `on` | network access for sandboxed tools, `on` or `off`; needs a sandbox |
| `--state-dir` | unset | runtime state directory (otherwise from XDG directories) |
| `--resume` | unset | resume a session by ID |
| `--resume-with` | unset | new prompt with a previous session as context |
| `--resume-last` | off | resume the most recent session |
| `--list-sessions` | off | list saved sessions and exit |
| `--ask-responder` | unset | shell command that answers the agent's questions (see below) |
| `--output-schema` | unset | inline JSON Schema for the result's `output` field |
| `--verbose` | off | NDJSON events on stderr |
| `--agent` | `default` | agent persona: `default`, `explorer` or another available name |
| `--system-prompt` | unset | file that replaces the persona part of the system prompt; tool docs, global AGENTS.md and the skill list are still added |
| `--system-prompt-append` | unset | file appended to the system prompt (repeatable) |
| `--system-prompt-as-user` | off | send the system prompt as the first user message |
| `--disable-memory` | off | no native memory, including on resume |
| `--skills-dir` | unset | extra skill directory (repeatable) |
| `--mcp` | unset | MCP server, `name:command args...` (repeatable) |
| `--mcp-config` | unset | `.mcp.json` file (repeatable) |
| `--trust-project-mcp` | off | start the servers in this project's `.evener/mcp.json`, and in the MCP config files its launch settings name, for this run without approving them |
| `--plugin-dir` | unset | Add a plugin root (repeatable). Use absolute paths so resume finds the same folders. |
| `--enabled-plugins` | unset | [Load only these manifest names](extensions.md#choose-plugins-for-one-session), separated by commas. An empty list selects none. |
| `--no-default-marketplaces` | off | don't add the default plugin marketplaces on first run |
| `--preload-tool` | unset | extra tool to load in full at start (repeatable) |
| `--code-mode` | off | [Code Mode](code-mode.md) |
| `--tool-mode` | `hybrid` | `hybrid`, `code_mode_only` or `direct`; `code_mode_only` enables Code Mode |
| `--code-llm-model` | unset | model for Code Mode's `llm.query` and `llm.map` |
| `--max-subagent-depth` | `2` | delegate nesting; `0` disables delegates. A resumed session keeps its saved depth |
| `--max-concurrent-delegates` | `50` | delegate turns running at once per session tree; `0` means the default |
| `--max-retained-terminal` | `2048` | finished delegate records kept per session; `0` means the default |
| `--share-task-store` | off | share the task list with child sessions |
| `--result-tool-name` | `communicate` | rename the result tool |
| `--context-strategy` | `compact` | `compact`, `session-log` or `ooda` |
| `--compact-at-percent` | `90` | context fill that starts compaction, 20 to 100; wins over a model's `compaction_threshold` when set. A resumed session keeps its value |
| `--provider-idle-timeout` | `10m` | longest silence from the provider; no total limit |
| `--openai-responses-continuation` | `off` | `off` or `auto` |
| `--commit-provenance` | `coauthor` | record session details in commit messages the model writes: `coauthor` or `off` |
| `--api-log` | `off` | `on` saves provider attempts in `<state-dir>/sessions/<id>.api.jsonl`. [Keep the log private](security.md#share-diagnostics-safely). |
| `--export-atif` | unset | write an ATIF v1.7 trajectory here when the session closes. OpenAI's per-item `usage.attribution` is exported only for turns recorded with this flag on |
| `--export-atif-provider-handles` | `redacted` | `redacted` or `raw-local` |
| `--cpu-profile` | unset | write a CPU profile to this file |
| `--trace` | unset | write an execution trace to this file |

The agent is reminded to compact its own context at 75%, or 5 points below a lower `--compact-at-percent`. A model-written summary is the fallback at 95%, or at a higher trigger.

### Answer questions in a script

For a new one-shot run, `--ask-responder` gives the agent a way to ask
multiple-choice questions. It doesn't enable free-form waits. You can't
combine it with `--resume`, `--resume-last`, or `--resume-with`.

After the initial input, Evener runs your command through `sh -c`
when questions are pending. The command runs on the host outside
the agent's sandbox. Use a trusted command. Treat questions as
untrusted data and keep secrets out of the reply and diagnostics.
If the script can't answer, have it exit nonzero.

The command reads one JSON object on stdin. Its `questions` array
contains the pending questions, including option labels. Evener omits
empty option descriptions from this JSON. Print one plain-text
answer covering the set. Evener trims stdout and submits it as
the next user input. It allows up to three calls, each with a
two-minute timeout subject to the run's own deadline.

Evener runs this loop before it waits for outstanding jobs to finish.
A completion can prompt the agent to ask another question during that
wait. The responder won't see it, and you can miss it even if you
check stderr.

**Check the result even after exit 0.** If the command fails, prints
only whitespace, or times out on its own, Evener can leave the question
unanswered and still exit successfully. The same applies if another
question remains after three calls. Look for `[ask-responder]` on
stderr and verify the final output before continuing. Expiry of the
run's own timeout fails the run.

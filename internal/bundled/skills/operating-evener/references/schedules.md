# Scheduled job reference

Exact behavior of scheduled jobs: the file format, run outcomes, and saved state. [Scheduled jobs](https://evener.org/docs/schedules.html) is the short guide for people.

## Create or change a job

A Manager session has the `schedule` tool: `list`, `get`, `create`, `update`, `delete`, `run_now`, and `runs`. `update` replaces the whole definition, so `get` the job first and resubmit every value that should stay. Omitted settings return to their defaults.

A Project Manager can manage jobs on its own hub that target ordinary sessions in its current Evener project, whoever created them. Use the session ref for a connected host. For `fresh` or `sticky`, the launch directory must be local and in the project. A sticky job's saved session must qualify too. An unreachable session is not a deleted one.

The hub sets `[project]` on `create` and `update`. The job keeps that project after the Manager exits or `state.json` resets. A Project Manager's `run_now` restricts just the attempt and leaves the next scheduled time alone. Missing history or an unavailable job can mean the hub cannot confirm its targets. Ask a Global Manager or the operator to change projects.

Any other session on the hub's machine writes a TOML file. The hub picks up new and changed files on its own.

```toml
name = "Morning CI triage"
cron = "0 8 * * 1-5"
timezone = "America/Los_Angeles"
cwd = "/srv/projects/myapp"
model = "anthropic/claude-sonnet-4-5"
prompt = """
Check overnight CI failures on main. Summarize any new flaky tests or regressions
and give the exact failing test names. Do not push or merge changes.
"""
```

`evener models list` shows the models this machine can name. Check the finished file:

```sh
evener doctor schedules
```

A scheduled run is unattended, so the prompt states what it must not do. A sandbox enforces a limit; a prompt only asks for one.

## Job files

Files live in `<hub_state_root>/schedules/`. The hub state root is `~/.local/state/evener` (or `$XDG_STATE_HOME/evener`) unless `hub_state_root` is set in `hub.toml`.

One file defines one job. The filename without `.toml` is the job ID: it matches `[a-z0-9][a-z0-9._-]{0,63}` and contains no `..`. Jobs created by a Manager get `sch_` IDs. A file with an unknown key or a mismatched `id` is reported with a warning and skipped until it is fixed.

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `id` | No | Filename | Must match the filename if set |
| `name` | No | `id` | Label on `/schedules` |
| `enabled` | No | `true` | `false` stops scheduling and cancels a pending run |
| `cron` | Yes | | Five-field cron, or `@hourly`, `@daily`, `@weekly`, `@monthly` |
| `timezone` | Yes | | IANA name such as `America/Los_Angeles` or `UTC` |
| `session` | No | `"sticky"` | `"sticky"`, `"fresh"`, or a session ref (`local:<id>` or `<host>:<id>`) |
| `cwd` | For `sticky` and `fresh` | | Absolute working directory for new sessions |
| `model` | For `sticky` and `fresh` | | Model as `provider/model` |
| `effort` | No | | Reasoning effort for new sessions |
| `sandbox` | No | Launch default | `"off"` or `"read-only"` for new sessions |
| `prompt` | Yes | | Sent as the user's message when the job fires |
| `grace` | No | `6h` | How late a run may start before it is recorded as `missed` (minimum `1m`) |
| `max_run` | No | `45m` | Longest run before the hub interrupts it (minimum `1m`) |
| `keep_runs` | No | `20` | Finished runs kept in history (at least 1) |

### Sandbox

Set `sandbox` by editing the file. It is refused with a session ref, and the `schedule` tool cannot set it. Without it, the job uses the policy in `launch.toml`. The host sandbox floor (`use_skill(skill_name="operating-evener", doc="references/sandboxing.md")`) still applies, so `sandbox = "off"` is rejected when `launch.toml` requires something stricter.

Setting `sandbox = "off"` is the user's decision. While a file sets it, the `schedule` tool also cannot change that job's `prompt`, `cwd`, `model`, `effort`, or `sticky`/`fresh` mode. That limit keeps an agent from redirecting an unsandboxed job, so leave the change to the user unless they ask for it.

## Which session runs it

- **`sticky`:** the first run creates a session and later runs send to it, so context carries over. If that session is deleted, the next run creates a new one.
- **`fresh`:** every run creates a new session.
- **A session ref:** every run goes to that existing session. If it is deleted, runs record `interrupted` (`target_missing`).

An archived Evener session resumes when a run arrives. A saved external harness session (Claude Code, Codex, and others) needs a live owner or a successful **Resume harness** first.

## When a run starts, waits, or is skipped

The hub checks every 5 seconds, and each job has at most one active run.

| Situation | What the hub does |
| --- | --- |
| The previous run is still going | Records `skipped` (`overlap_skip`) |
| The target no longer belongs to the saved project | Records `skipped` (`project_mismatch`); check the session and launch directory before the next slot |
| The session is waiting on the user's answer | Leaves the question open and waits (`queued_behind_ask`) until the session is idle or `grace` runs out |
| The session has queued input, a pending approval, or an unprocessed change | Waits within `grace` (`target_busy`) |
| The session is busy with an ordinary turn and nothing waits on the user | Interrupts that turn and sends the scheduled prompt |
| A run exceeds `max_run` | Interrupts it |

An interrupt does not undo what the turn already did.

After sleep or downtime, the hub considers only the latest missed time, so there is no burst of catch-up runs. Times skipped by a spring-forward clock change do not run. Times repeated by a fall-back change run once, the first time.

## Paused jobs

Five `failed` or `interrupted` runs in a row pause the job. A successful run resets the count. Turning on **Enabled** at `/schedules` clears the pause, and the schedule resumes from that moment. A Manager can clear it with `get` followed by a full `update` with `job.enabled = true`. Setting `enabled = true` in the file does not clear it.

**Run now** refuses when the job or session is busy. It does not change the schedule or clear a pause.

## Saved state

`state.json`, next to the job files, holds run history, failure counts, pauses, pending and active runs, and each sticky job's session. Deleting it resets all of that: paused jobs can run again, and the hub loses track of a scheduled turn that is under way. Job files and session transcripts stay.

## Check command

```sh
evener doctor schedules --hub-config /path/to/hub.toml --json
```

It changes nothing. It reports invalid job files, a corrupt or read-only `state.json`, and paused or failing jobs. `--hub-config` selects a non-default hub config, and `--schedules-dir` points at a directory. `--state-dir` selects where to look for sessions; `EVENER_STATE_DIR` is ignored.

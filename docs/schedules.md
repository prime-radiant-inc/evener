# Scheduled jobs

A scheduled job sends a prompt to an Evener session on a cron schedule. Use one for recurring work such as a morning CI check or a weekly dependency review; the hub runs it even after you close the session.

## Create your first schedule

On the hub's machine, save this file as `~/.local/state/evener/schedules/morning-ci-triage.toml`. Change `cwd` to a project that exists there and `model` to one you have configured.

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

This runs at 8:00 on weekdays. Check the file:

```sh
evener doctor schedules
```

Then open `/schedules` in the browser (or run **Open schedules** from the command palette). You should see **Morning CI triage** with its next run time. Choose **Run now** to try it, and follow the session link to watch. The hub picks up new files on its own.

A scheduled run is unattended. Say in the prompt what it must not do, and use a [sandbox](sandboxing.md) for anything you need enforced.

A [Manager session](automation.md#manager-sessions) can also create schedules for you with its `schedule` tool.

## Job file reference

Files live in `<hub_state_root>/schedules/`. The hub state root is `~/.local/state/evener` (or `$XDG_STATE_HOME/evener`) unless `hub_state_root` is set in `hub.toml`.

One file defines one job. The filename without `.toml` is the job ID: lowercase, matching `[a-z0-9][a-z0-9._-]{0,63}`, with no `..`. Jobs created by a Manager get `sch_` IDs. A file with an unknown key or a mismatched `id` is reported with a warning and skipped until you fix it.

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
| `sandbox` | No | Launch default | `"off"` or `"read-only"` for new sessions; see below |
| `prompt` | Yes | | Sent as your message when the job fires |
| `grace` | No | `6h` | How late a run may start before it is recorded as `missed` (minimum `1m`) |
| `max_run` | No | `45m` | Longest run before the hub interrupts it (minimum `1m`) |
| `keep_runs` | No | `20` | Finished runs kept in history (at least 1) |

`sandbox` can only be set by editing the file, never with a session ref, and never by a Manager. Without it, the job uses the policy in `launch.toml`. The [host sandbox floor](configuration.md#merge-rules) still applies, so `sandbox = "off"` is rejected when `launch.toml` requires something stricter. When a file sets `sandbox = "off"`, a Manager also cannot change that job's `prompt`, `cwd`, `model`, `effort` or `sticky`/`fresh` mode; edit the file.

## Choose which session runs it

- **`sticky` (default):** the first run creates a session and later runs send to it, so context carries over. If you delete that session, the next run creates a new one.
- **`fresh`:** every run creates a new session.
- **A session ref:** every run goes to that existing session. If it's deleted, runs record `interrupted` (`target_missing`).

An archived Evener session resumes when a run arrives. A saved [external harness](external-harnesses.md) session does not once its owner has exited: it needs a live owner or a successful **Resume harness** first.

## Why a run didn't happen

The hub checks every 5 seconds, and each job has at most one active run.

| Situation | What the hub does |
| --- | --- |
| The previous run is still going | Records `skipped` (`overlap_skip`) |
| The session is waiting on your answer | Leaves the question open and waits (`queued_behind_ask`) until the session is idle or `grace` runs out |
| The session has queued input, a pending approval or an unprocessed change | Waits within `grace` (`target_busy`) |
| The session is busy with an ordinary turn and nothing waits on you | **Interrupts that turn** and sends the scheduled prompt |
| A run exceeds `max_run` | Interrupts it |

An interrupt doesn't undo what the turn already did.

After sleep or downtime, the hub considers only the latest missed time, so you don't get a burst of catch-up runs. Times skipped by a spring-forward clock change don't run. Times repeated by a fall-back change run once, the first time.

### A job paused itself

Five `failed` or `interrupted` runs in a row pause the job. A successful run resets the count. Turn on **Enabled** on `/schedules` to clear the pause; the schedule resumes from now. Setting `enabled = true` in the file does not clear it. A Manager can clear it with `get` followed by a full `update` with `job.enabled = true`.

## Manage jobs

`/schedules` shows each job's schedule, next run, target session, settings, state, failure count and latest outcome, with run history. It has:

- **Run now:** refuses if the job or session is busy. It doesn't change the schedule or unpause the job.
- **Enabled:** turns scheduling on or off.
- Delete: removes the job file and cancels an active run.

The page doesn't edit definitions; change the file or ask a Manager. Run results and blocked runs show here and don't add anything to **Needs you**.

The Manager `schedule` tool has `list`, `get`, `create`, `update`, `delete`, `run_now` and `runs`. `update` replaces the whole definition, so `get` it first and resubmit every value you want to keep. Omitted settings reset to their defaults.

## Runtime state

`state.json`, next to the job files, holds run history, failure counts, pauses, pending and active runs, and each sticky job's session. Deleting it resets **all** of that: paused jobs can run again and the hub loses track of a scheduled turn that is under way. Job files and session transcripts stay.

## Check the health of your schedules

Run this on the hub's machine:

```sh
evener doctor schedules
evener doctor schedules --hub-config /path/to/hub.toml --json
```

It changes nothing. It reports invalid job files, a corrupt or read-only `state.json`, and paused or failing jobs. Use `--hub-config` for a non-default hub config, or `--schedules-dir` to point at a directory. `--state-dir` selects where to look for sessions, and `EVENER_STATE_DIR` is ignored. See [troubleshooting](troubleshooting.md).

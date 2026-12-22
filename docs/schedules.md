# Scheduled jobs

Scheduled jobs run recurring Evener sessions on a wall-clock cron schedule. The hub owns schedule definitions, runtime state, and dispatch, so schedules survive individual session exits and host sleeps.

Schedules always send a prompt to an Evener session rather than running a bare shell command.

## Where schedules live

Each hub keeps its schedules under `<hub_state_root>/schedules/`:

```text
<hub_state_root>/schedules/
  <id>.toml     # human- or Manager-authored job definition
  state.json    # hub-owned runtime state and bounded run history
```

- **`<id>.toml`** holds the job definition. One file per job; the filename stem must be lowercase (`[a-z0-9][a-z0-9._-]{0,63}` without `..`) and is the job's canonical ID. Jobs created through a Manager session receive `sch_`-prefixed IDs.
- **`state.json`** holds hub-owned state: last evaluated slot, consecutive failure streak, fail-streak pause flag, sticky target session reference, active or pending run metadata, and bounded run history and outcome notices.
- **Next fire is derived on demand** from `<id>.toml`, the last evaluated slot, and the current wall clock. Deleting `state.json` resets **all** scheduler runtime state — clearing fail-streak pauses, evaluated-slot markers, pending attempts, active-run tracking, sticky bindings, and run history (an enabled paused job can run again and the hub loses tracking for any in-flight scheduled turn) — while your `<id>.toml` definitions and session transcripts survive.

## Write a job definition

Create a `.toml` file under `<hub_state_root>/schedules/` (or ask a [Manager session](automation.md#manager-sessions) to create one with its `schedule` tool). Unknown keys and mismatched `id` fields are rejected with a warning and skipped until fixed.

```toml
name = "Morning CI triage"
cron = "0 8 * * 1-5"
timezone = "America/Los_Angeles"
session = "sticky"
cwd = "/srv/projects/myapp"
model = "anthropic/claude-sonnet-4-5"
effort = "medium"
grace = "2h"
max_run = "30m"
keep_runs = 20
prompt = """
Check overnight CI failures on main. Summarize any new flaky tests or regressions
and post the exact failing test names. Do not push or merge changes.
"""
```

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `id` | No | Filename stem | Must match the filename stem when specified. |
| `name` | No | `id` | Label displayed on `/schedules`. |
| `enabled` | No | `true` | Set to `false` to pause scheduling (also cancels any pending wait). |
| `cron` | Yes | — | Standard 5-field Vixie cron or `@hourly`, `@daily`, `@weekly`, `@monthly`. |
| `timezone` | Yes | — | Explicit IANA timezone (for example `America/Los_Angeles` or `UTC`). |
| `session` | No | `"sticky"` | `"sticky"`, `"fresh"`, or an explicit session ref (`local:<id>` or `<host>:<id>`). |
| `cwd` | For `sticky`/`fresh` | — | Absolute working directory path for newly created sessions. |
| `model` | For `sticky`/`fresh` | — | Provider-qualified model ID (for example `anthropic/claude-sonnet-4-5`). |
| `effort` | No | — | Optional reasoning effort for newly created sessions. |
| `sandbox` | No (operator TOML only) | Launch default | Optional explicit sandbox override (`"off"` or `"read-only"`) accepted by the TOML parser for newly created `sticky`/`fresh` sessions; omitting `sandbox` inherits the configured `launch.toml` policy. At launch, overrides are still enforced against the [host sandbox floor](configuration.md#merge-rules) (so `sandbox = "off"` is rejected when global `launch.toml` requires a stricter mode). Forbidden on explicit refs and not writable via the Manager `schedule` tool. |
| `prompt` | Yes | — | Prompt sent as a user turn when the job fires. |
| `grace` | No | `6h` | Maximum lateness (minimum `1m`) before a due slot records `missed`. |
| `max_run` | No | `45m` | Maximum run duration (minimum `1m`) before the hub interrupts the active turn. |
| `keep_runs` | No | `20` | Terminal run records retained in `state.json` per job (`>= 1`). |

### Daylight saving time and host sleep

- **Spring-forward gap:** Wall times that do not exist on a spring-forward transition are skipped rather than shifted.
- **Fall-back repeat:** Ambiguous repeated wall times fire once, at the earlier offset.
- **Host sleep / downtime:** When the hub wakes after downtime, it evaluates only the single latest missed slot against `grace`, avoiding a flood of backfilled runs.

## Session target modes

Archived native Evener sessions remain valid wake targets and auto-resume when a scheduled turn arrives. An explicit ref targeting a saved [external harness (ACP)](external-harnesses.md) thread does not auto-resume after its owner exits: the harness needs a live owner or a successful manual **Resume harness** before dispatch.

- **`sticky` (default):** The first fire creates a non-interactive session and remembers its ref in `state.json`. Later fires send turns to that same session so context carries over. If the sticky session is deleted, the next fire creates a replacement.
- **`fresh`:** Every fire creates a brand-new non-interactive session.
- **Explicit session ref (`local:<id>` or `<host>:<id>`):** Every fire targets an existing local or remote session. If that session is deleted, fires record `interrupted` (`target_missing`) rather than spawning a replacement.

## How dispatch handles busy targets and failures

The hub checks scheduled jobs every 5 seconds. Each job has at most one active run:

- **Overlap:** If the job's previous scheduled run is still active when the next cron slot arrives, the new slot is recorded as `skipped` (`overlap_skip`).
- **Pending question:** If the target session is waiting on a human answer (`ask_user` or awaiting answer), the scheduler leaves the question open, parks the scheduled fire as `queued_behind_ask`, and waits until the target is idle (or `grace` expires).
- **Busy target:** If the target has queued input, pending approvals, or unincorporated mutations, the scheduler waits inside `grace` (`target_busy`) without interrupting human input. If the target has a plain active turn with no pending human decision or queued input, the scheduler interrupts that turn and delivers the scheduled prompt once the turn settles.
- **Run timeout (`max_run`):** If a scheduled turn runs longer than `max_run`, the hub interrupts it.
- **Fail-streak pause:** Five consecutive `failed` or `interrupted` runs pause the job automatically (`paused_by = "fail_streak"` in `state.json`). A successful run resets the streak to zero. To clear a fail-streak pause, click **Enable** on `/schedules`, or use a Manager `schedule` `get` followed by a full `update` that resubmits all editable fields with `job.enabled = true` (which clears the pause and streak and rebases the schedule to now without backfilling paused slots); hand-editing `enabled = true` in `<id>.toml` alone leaves `paused_by = "fail_streak"` in place.
- **Outcome notices:** Each scheduled slot records a `delivered` or `blocked` notice visible on `/schedules` without hijacking your sidebar's **Needs you** attention queue.

## Manage schedules in the browser or from a Manager

### Web `/schedules` page

Open `/schedules` in the browser to inspect and control jobs on the connected hub:

- View every job's name, ID, cron expression and timezone, next fire time, target session link, `cwd`, `model`/`effort`, prompt preview, active or pending state, fail streak, and latest outcome notice.
- Expand a job's run history to review recent runs and outcomes.
- Use **Run now** (fails immediately if the job or target is busy; never advances the cron watermark or unpauses a paused job), **Enable** / **Disable**, or **Delete** (removes `<id>.toml` and cancels any active run).

The `/schedules` page is for inspection and operational controls; edit definitions in `<hub_state_root>/schedules/<id>.toml` or through a Manager session.

### Manager `schedule` tool

A [Manager session](automation.md#manager-sessions) has the `schedule` tool with seven actions: `list`, `get`, `create`, `update`, `delete`, `run_now`, and `runs`. `update` replaces the entire job definition rather than patching individual fields: retrieve the current definition with `get` first and resubmit every desired editable value (omitting optional settings such as `grace`, `max_run`, or `keep_runs` resets them, and sending only `enabled` fails validation). Manager sessions cannot set or weaken `sandbox` on scheduled jobs; when a job's operator-authored TOML explicitly sets `sandbox = "off"`, Manager updates to its `prompt`, `cwd`, `model`, `effort`, or `sticky`/`fresh` target mode are refused — edit `<id>.toml` directly instead.

## Diagnose schedules

Run the read-only health check on the hub host (pass `--hub-config PATH` when the hub uses a non-default config file, or `--schedules-dir PATH` to point directly at a schedules directory):

```sh
evener doctor schedules
evener doctor schedules --hub-config /path/to/hub.toml --json
```

`evener doctor schedules` validates every `.toml` definition and `state.json`, flags syntax or schema errors, reports corrupt or read-only state files, and shows paused or failing jobs. `--state-dir` selects the session lookup root (distinct from the schedule store selected by `--hub-config` / `--schedules-dir`), and this command ignores `EVENER_STATE_DIR`. See [CLI reference](cli.md) and [Troubleshooting](troubleshooting.md).

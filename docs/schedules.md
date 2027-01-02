# Scheduled jobs

Have Evener do a task on a timetable, such as checking CI every weekday morning. The hub starts each run, so nothing needs to be open, but the hub's machine has to be on.

## Set one up

Ask Evener, in a session on the hub's machine:

> Every weekday at 8am Pacific, check last night's CI failures on main in /srv/projects/myapp and summarize anything new. Don't push or merge.

Say when it should run, which project it's for and what it must not do. Nobody is watching a scheduled run, and Evener doesn't ask before running a command. If a limit has to hold, tell Evener to run the job in a read-only [sandbox](sandboxing.md).

Then run **Open schedules** from the command palette (`Cmd+K` or `Ctrl+K`), or open `http://127.0.0.1:9180/schedules`. Check the next run time, and choose **Run now** to try it.

## Keep the conversation or start fresh

A job normally uses the same session every time, so it remembers earlier runs. You can ask for a new session on each run, or have the job send to a session you already have.

If you use a session you also work in, a scheduled run **interrupts whatever it's doing**. It waits if the session has a question or approval open for you.

## Project Managers

Ask a [Project Manager](automation.md#manager-sessions) to schedule work for its project. It can also inspect, change, run or delete existing jobs for that project, including ones you created. It can't target another Manager. For a session on a connected host, give it the session link. New scheduled sessions start on the Manager's own hub.

When a Project Manager creates or replaces a job, the hub saves the project with the job. The schedule still runs after the Manager exits. **Run now** leaves the definition and next scheduled time alone.

## Check, pause or delete a job

`/schedules` shows each job's next run, its last result and its history. Turn off **Enabled** to pause a job. Deleting a job also cancels a run in progress. To change the task or the time, ask Evener.

Results stay on this page and in the session. A failed run doesn't appear under **Needs you**.

## If a job didn't run

- **The machine was asleep or off.** When the hub is back it runs the latest missed time, if that was less than six hours ago. Earlier ones are skipped.
- **The last run was still going.** The new one is skipped. A run is stopped after 45 minutes.
- **It failed five times in a row.** The job pauses. Fix the cause, then turn **Enabled** back on.
- **The project changed.** A `project_mismatch` result means the target no longer matches the job's saved project. Check the target session and the launch directory. Future runs resume when they match again. To deliberately change projects, ask a Global Manager to replace the job or edit its definition yourself.

You can ask Evener to change the six-hour and 45-minute limits. For anything else, ask it why the job didn't run, or run `evener doctor schedules` on the hub's machine.

Writing job files yourself? See the [scheduled job reference](../internal/bundled/skills/operating-evener/references/schedules.md).

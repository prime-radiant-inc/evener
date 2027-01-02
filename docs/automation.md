# Scripts, CI and Managers

Run Evener from a script or CI job and check what it did. For work on a timetable, see [scheduled jobs](#scheduled-jobs). To have one session watch and steer others, start a [Manager](#manager-sessions).

## Before you run unattended

You need a [working provider](connecting-a-provider.md) and a disposable checkout of the repository.

- **The sandbox is off by default, and Evener doesn't ask before running a command.** "Read only" in a prompt enforces nothing. Use `--sandbox`.
- Review the repository's instructions, hooks, plugins and MCP configuration. They can run code.
- Don't give a review job production credentials, deploy permissions or a writable production checkout.

## Capture one result

This writes private output to a fresh directory and doesn't retry. Replace `provider/model` with a model you have.

```sh
umask 077
report_dir=$(mktemp -d "${TMPDIR:-/tmp}/evener-review.XXXXXX") || exit 1
if evener --model provider/model --timeout 2m --max-rounds 8 \
  --sandbox read-only --sandbox-net off \
  'Inspect this repository without changing files. Name three public entry points with their file paths. Do not start services.' \
  >"$report_dir/result.txt" 2>"$report_dir/diagnostics.txt"
then
  if grep -q '[^[:space:]]' "$report_dir/result.txt"; then
    printf 'Result to review: %s/result.txt\n' "$report_dir"
  else
    printf 'Invocation succeeded but produced no substantive result: %s\n' "$report_dir" >&2
    exit 1
  fi
else
  status=$?
  printf 'Evener exited %s. Inspect %s/diagnostics.txt before retrying.\n' "$status" "$report_dir" >&2
  exit "$status"
fi
```

A successful exit means the run finished, not that the answer is right. Check the result against the source. For changes, run the project's tests and read the diff; don't accept the agent's own summary. Reports can contain sensitive prompts, paths and output, so keep them private and delete them when done.

`--sandbox-net off` blocks the network for tools. Evener still reaches the model provider, using your credentials.

To send a longer prompt, redirect a file you trust: add `< prompt.txt` and leave off the quoted prompt. A prompt argument replaces stdin; they aren't joined. Run from the repository or set `--dir`.

## Get structured output

Put fields your script needs under `output.data`. The command prints
the final reply. With a nonempty `data` object, that reply normally
contains `message`, `data`, and `artifacts`. A custom top-level field
such as `output.summary` can pass validation and still disappear from
stdout.

This example uses `jq` to check for a single reply with a nonblank
summary. Replace `provider/model` with your model.

```sh
schema='{"type":"object","properties":{"data":{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"],"additionalProperties":false}},"required":["data"],"additionalProperties":false}'
result=$(evener --model provider/model --timeout 2m --max-rounds 8 \
  --sandbox read-only --sandbox-net off --output-schema "$schema" \
  'Summarize this repository in output.data.summary in your final result.') || exit "$?"
printf '%s\n' "$result" | jq -es '
  length == 1 and (.[0].data.summary | type == "string" and test("\\S"))
' >/dev/null || exit 1
printf '%s\n' "$result" | jq -r '.data.summary'
```

Check the summary against the source. `--output-schema` constrains
the result tool's `output` argument. Define fields inline as above.
A reference such as `#/$defs/summary` can point outside your schema
once Evener nests it under `output`. If compilation fails, the tool
can keep its default fields.

Evener can add fields to the printed reply, return text, or replace
a reply through a hook. Test the fields you use even after a
successful exit.

For routing, set `EVENER_ALLOWED_DECISIONS` to a list such as
`review,revise`. Use a self-contained object schema with a
`properties` map, as above. Evener adds a required `decision` to the output.
Check the printed `.decision` against your list before acting. A routing choice
grants no tool permissions. Supply the schema and choices again when
you resume.

## Handle completion, cancellation and retries

If a script starts tests in a background job, a progress message can
appear before the tests finish. A quiet wait leaves a note in the
session history. Neither tells you whether the tests passed. Check
the final result and the test output. A one-shot run and its delegates
cannot set timers. Use a persistent session to schedule a wake.

- **Wait for Evener to exit.** Ask the agent to watch each test
  job until it finishes. If only background jobs remain, Evener can
  ask the agent twice what to do about unwatched jobs, then exit
  and stop unfinished work. A build that outlasts the foreground
  wait becomes a background job too.
- **Keep unattended work under Evener's control.** A detached
  command can outlive the run. Its PID confirms launch only.
  Evener collects neither its output nor its exit status for you.
- **Set both `--timeout` and a CI deadline.** The first SIGINT or
  SIGTERM asks for a clean stop. A second forces exit and can lose
  saved state.
- **A provider usage limit fails the run.** A one-shot run doesn't wait for the reset.
- **Look before you retry.** Running the same prompt again can repeat commands and external writes. Inspect the session and filesystem, then continue with `--resume SESSION_ID` or start over with the old context with `--resume-with SESSION_ID`. Neither guarantees something happens only once. See [resume a session](cli.md#resume-or-inspect-a-saved-session).

To look around without starting a model task, use `evener --list-sessions`, `evener doctor --help` and `evener providers list`. Don't remove the sandbox to get a run through.

Starting sessions from your own program? See [Integrations](integrations.md).

## Check saved sessions for repeated failures

Look for repeated tool errors and loop warnings without a hub or a
model call. These commands scan recent sessions across projects on
this host. For a separate history directory, add the same `--state-dir`
to both commands and every follow-up, including `jobs` and `watches`.
A directory under `evener/projects` can still include sibling projects
in the scan.

```sh
evener doctor sessions --since 24h --json
evener doctor audit --runbook error-loop --since 24h --json
```

Both commands look for session metadata first, then apply the time
window to the transcript's last modification time. A transcript without
its `.meta.json` file can be missing from both reports. If you know its
selector, try `audit --sessions` for that transcript. Checks can use complete records from any point in those sessions.
If you resumed an old session, inspect the relevant turns before
attributing an error to the latest run.

For a known batch, replace `--since 24h` on `audit` with `--sessions`
and a comma-separated list of distinct session selectors. Prefer
qualified references from `transcript_ref`. Keep reports private.

1. Compare `sessions_checked` and `unreadable` with your list.
   Repeated selectors can count a session twice. A successful read
   can skip an unfinished last record in a transcript or job journal.
   Check `evener doctor jobs SESSION --json` for `job_journal_torn_tail`
   in `diagnostics`. If a write was in progress, check again when it ends.
2. Read `findings` and `summary`. The same session can trigger both
   checks. A successful command can return findings.
3. Complete the steps in `manual` before drawing a conclusion. Even
   when the text report says “no findings — healthy”, manual work
   or unreadable sessions can remain.

The other automated runbooks are `assistant-fabrication`,
`run-timeout-waste`, `stale-notification`, and `truncation-waste`.
The two watch runbooks, `observer-self-loop` and `watch-delivery-health`,
return instructions for manual checks. Ask an agent with the
`doctoring-evener` skill to perform those checks, or inspect the
sessions with `evener doctor watches` yourself.

## Scheduled jobs

The hub can run a task on a timetable, so you don't need `cron` or a CI schedule. Ask Evener to set one up, and manage jobs at `/schedules` in the web app. See [Scheduled jobs](schedules.md).

<a id="watch-the-top-level-roster"></a>
<a id="manager-discovery-status-and-bounded-reads"></a>
<a id="start-an-independent-worker-from-a-manager"></a>
<a id="apply-human-controls-from-a-manager"></a>

## Manager sessions

When starting a native Evener session, find **Manager** under **Advanced** on the web or **Options** → **Agent** on iOS.

- **Off** (the default) starts an ordinary session.
- **All projects** starts a Global Manager. It can manage any session its hub can reach, including other Managers.
- **This project only** starts a Project Manager. It can manage ordinary sessions and [scheduled jobs](schedules.md#project-managers) in this Evener project. It can't manage another Manager, even in the same checkout.

Both kinds of Manager can reach connected hosts. Evener groups clones and worktrees by their shared recorded repository. Otherwise the project is specific to a directory on one host. Matching paths on two machines aren't enough. If the hub loses track of a session's project, a Project Manager's watch pauses until the hub can confirm it again.

For example, ask a Project Manager:

> Watch the test session on the build host. Every weekday at 8am Pacific, have it summarize the overnight failures. Don't push or merge.

From a shell, use `evener serve --manager` for a Global Manager or `evener serve --project-manager` for a Project Manager. For an installed full-mode ACP harness, add `--acp-harness <id>` to either command. Only the CLI supports starting an ACP Manager. One-shot runs can't be Managers.

The session list shows the role. Resume, restart and Clear keep it. Forks, delegates and new sessions don't inherit it. **This project only** limits the Manager tools. Use a [sandbox](sandboxing.md) to limit what commands can do.

To start an independent worker in a directory you specify, ask a native Evener **Global Manager** with delegation enabled:

> Start a worker in /srv/projects/myapp to fix the failing tests. Tell me when it has a question or finishes.

The worker can keep running after the Manager's turn ends. Only a native Global Manager can use `delegate` with `hub` to start one. Project Managers can still use ordinary delegation and [same-project starts](#sessions-that-start-sessions) where enabled.

A Manager can answer questions and decide sandbox approvals for sessions it supervises. It cannot decide ACP permission requests. It can also send messages, stop work, and archive or delete sessions. Your tool policy still applies, so say what the Manager must not do.

<a id="manager-questions-and-fenced-answers"></a>

If the hub connection drops, Manager tools become unavailable and ordinary work continues. A Manager on another machine uses that machine's hub; see [remote Managers](evener-hub-remote-operations.md#managers-on-remote-machines).

The exact tool requests are in the [Manager tool reference](../internal/bundled/skills/operating-evener/references/managers.md).

## Sessions that start sessions

A native root session allowed to spawn sessions can call `start_session` with a required `task`. It starts an independent ordinary session in the same project and returns that session's canonical link.

The new session records the task exactly as the starting agent wrote it and credits that agent. The model receives a [labeled assignment](product/session-input.md#tasks-from-starting-sessions) that carries no human approval. A leading slash stays literal.

The new session is not a delegate (see [Delegates, jobs and watches](concepts.md#delegates-jobs-and-watches)). The starting session gets no management or supervision authority over it, and the two sessions use ordinary [messages from other sessions](product/session-input.md#messages-from-other-sessions) rules if they exchange messages.

Session spawning is off by default. See [configuration](configuration.md#session-spawning) for the host default, per-launch override, `--session-spawning`, preserved grants and recursive starts.

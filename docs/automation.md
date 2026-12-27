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

- **Wait for the process to exit.** It can keep working after the first answer while background jobs and delegates finish. Detached processes can outlive it, so don't let an unattended run start them.
- **Set two deadlines:** `--timeout` and your CI job's. The first SIGINT or SIGTERM asks for a clean stop; a second forces exit and can lose saved state.
- **A provider usage limit fails the run.** A one-shot run doesn't wait for the reset.
- **Look before you retry.** Running the same prompt again can repeat commands and external writes. Inspect the session and filesystem, then continue with `--resume SESSION_ID` or start over with the old context with `--resume-with SESSION_ID`. Neither guarantees something happens only once. See [resume a session](cli.md#resume-or-inspect-a-saved-session).

To look around without starting a model task, use `evener --list-sessions`, `evener doctor --help` and `evener providers list`. Don't remove the sandbox to get a run through.

Starting sessions from your own program? See [Integrations](integrations.md).

## Scheduled jobs

The hub can run a task on a timetable, so you don't need `cron` or a CI schedule. Ask Evener to set one up, and manage jobs at `/schedules` in the web app. See [Scheduled jobs](schedules.md).

<a id="watch-the-top-level-roster"></a>
<a id="manager-discovery-status-and-bounded-reads"></a>
<a id="start-an-independent-worker-from-a-manager"></a>
<a id="apply-human-controls-from-a-manager"></a>

## Manager sessions

A Manager can find, watch and control sessions its hub can reach, including sessions you started separately, sessions on connected hosts and other Managers.

When starting a native Evener session, select **Start as Manager** under **Advanced** on the web or **Options** → **Agent** on iOS. The hub rejects this option for external ACP harnesses.

From the command line, use `evener serve --manager` for native Evener or `evener serve --manager --acp-harness <id>` for an installed ACP harness configured for full mode. A one-shot run can't be a Manager.

The choice is permanent for that session. It survives resume, restart and Clear; forks and new sessions don't get it. The session list marks Managers with a chip.

For example, ask a native Evener Manager with delegation enabled:

> Start a worker in /srv/projects/myapp to fix the failing tests. Tell me when it has a question or finishes.

The worker is an independent session. It can keep running after the Manager's turn ends. A full-mode ACP Manager can supervise existing sessions, but it can't use `delegate` with `hub` to start a worker.

A Manager can answer other sessions' questions and approvals, send them messages, stop their work, and archive or delete sessions. Your tool policy still applies, so say what it must not do.

<a id="manager-questions-and-fenced-answers"></a>

If it says Manager tools are unavailable, the hub connection dropped; ordinary work continues. A Manager on another machine uses that machine's hub; see [remote Managers](evener-hub-remote-operations.md#remote-manager-and-input-support).

The exact tool requests are in the [Manager tool reference](../internal/bundled/skills/operating-evener/references/managers.md).

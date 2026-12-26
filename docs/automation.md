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

```sh
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox read-only --sandbox-net off \
  --output-schema '{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"],"additionalProperties":false}' \
  'Summarize this repository in the summary field of your final structured output.'
```

Parse stdout, validate it against the same schema and check the content. A model can return something that doesn't match, even with exit 0.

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

## Sessions that start sessions

A native root session allowed to spawn sessions can call `start_session` with a required `task`. It starts an independent ordinary session in the same project and returns that session's canonical link.

The new session records the task exactly as the starting agent wrote it and credits that agent. The model receives a [labeled assignment](product/session-input.md#tasks-from-starting-sessions) that carries no human approval. A leading slash stays literal.

The new session is not a delegate (see [Delegates, jobs and watches](concepts.md#delegates-jobs-and-watches)). The starting session gets no management or supervision authority over it, and the two sessions use ordinary [messages from other sessions](product/session-input.md#messages-from-other-sessions) rules if they exchange messages.

Session spawning is off by default. See [configuration](configuration.md#session-spawning) for the host default, per-launch override, `--session-spawning`, preserved grants and recursive starts.

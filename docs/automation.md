# Automate a task

Run Evener from a script or CI job: give it a bounded task, capture the result and check it. For work that repeats on a timetable, use [scheduled jobs](#scheduled-jobs); to have one session watch and steer others, start a [Manager](#manager-sessions).

## Before you run unattended

You need Evener with a [working provider](getting-started.md), a POSIX shell and a host where the sandbox works. Run the commands below in a disposable checkout of the repository you want to inspect.

Review repository instructions, hooks, plugins and MCP configuration first. Those extensions can execute code. The default sandbox is **off**; a prompt saying “read only” does not enforce that restriction. Do not give a CI job production credentials, deploy permissions or a writable production checkout merely because the task is a review.

## Capture one result

This recipe writes private output into a fresh directory, so it never overwrites an earlier run, and it does not retry. Replace `provider/model` with a model you have.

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

A successful exit means the run finished, not that the answer is right. Open the result and check each path and entry point in the source. For a change-producing task, run the project's acceptance tests and inspect the diff; do not use the agent's own summary as the acceptance oracle. Keep reports private because prompts, paths, tool output and provider diagnostics can contain sensitive information. Remove each report when you no longer need it.

`--sandbox-net off` restricts sandboxed tool egress, not the host-side provider connection. A hosted model still needs its configured credentials and network route.

## Supply a prompt file

Redirect a trusted UTF-8 text file into the same bounded invocation:

```sh
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox read-only --sandbox-net off < prompt.txt
```

Run from the intended working directory, or set `--dir`. The prompt is read to EOF before the run begins. Command-line prompt arguments override stdin; do not accidentally supply both and expect concatenation.

## Request structured output

Pass a schema document as one quoted argument. This example requests a result object; it does not turn diagnostics into JSON.

```sh
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox read-only --sandbox-net off \
  --output-schema '{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"],"additionalProperties":false}' \
  'Summarize this repository in the summary field of your final structured output.'
```

In a script, capture stdout and stderr separately as above. Parse stdout with your application's JSON parser, validate against the same schema, then check the content. Reject missing output, malformed JSON or a schema mismatch even after exit 0. Model compliance is not a deterministic guarantee.

## Handle completion, cancellation and retries

The CLI can continue after the first assistant answer while it drains background jobs and delegates. Wait for process exit before accepting stdout as the final result. Managed shell jobs belong to the session; detached processes do not and can survive it. Never ask an unattended review to launch detached services unless your supervisor separately owns their cleanup.

Use `--timeout` and a CI supervisor deadline together. The first SIGINT or SIGTERM requests graceful cancellation; a repeated signal forces exit and can prevent cleanup or export. Do not confuse a provider idle deadline with a total run deadline. See [CLI output and exits](cli.md#output-and-exits).

After an interruption, inspect the saved session and the filesystem before you start again. Running the same prompt again can repeat shell commands and external writes. `--resume SESSION_ID` continues the work; `--resume-with SESSION_ID` starts a new session with the old context. Neither guarantees that something happens only once. See [resume or inspect a saved session](cli.md#resume-or-inspect-a-saved-session), and pass `--state-dir` in scheduled scripts if the same ID could exist in more than one project.

If you start sessions over AppWire, a `thread/start` that fails after spawning returns `createdRef` and `createdInstanceId` in its error data. Inspect that session instead of starting again. If there is no `createdRef`, you do not know that nothing was spawned, so do not retry automatically. `mutationOutcome: "notAccepted"` means the request was refused before anything started.

## Diagnose without starting a model task

```sh
evener --version
evener --list-sessions
evener doctor --help
evener models list --help
evener providers list --help
```

Use `evener doctor` to inspect saved state, then fix the setup or runtime failure. Do not remove the sandbox to get an unattended run through.

For a long-running application, see [AppWire integration](integrations.md). For background jobs and delegates, see [Job control](job-control.md).

## Scheduled jobs

For work that repeats on a cron schedule, the hub can run it for you instead of an external `cron` or CI job. Manage schedules at `/schedules` in the web app, or ask a Manager session. Each one is a file at `<hub_state_root>/schedules/<id>.toml`, and `evener doctor schedules` checks them offline. See [Scheduled jobs](schedules.md) for the syntax, timezones, session reuse and run history.

## Manager sessions

The exact requests are in the [Manager reference](managers.md).

A Manager is a session that can find, watch and control the other sessions its hub can reach, including ones on connected hosts and other Managers. Use it to supervise several workers from one conversation.

Start one with the **Start as Manager** switch under **Advanced options** in the web app's new session form, with `evener serve --manager`, or with `manager: true` in AppWire `thread/start`. Anyone allowed to start a session can do this. A one-shot `evener` run cannot be a Manager.

The choice is permanent for that session: it survives resume, restart and Clear, and forks and new sessions do not inherit it. Session details and session lists mark Managers. A Manager on another machine uses that machine's hub; see [remote Manager and input support](evener-hub-remote-operations.md#remote-manager-and-input-support).

Then ask it in plain words. The rest of this section describes the tools it uses, for when you need to know what it can and cannot do. Your tool policy still applies to all of them. If the hub connection drops, Manager calls report unavailable and ordinary work continues.

### Watch the top-level roster

`job_watch` with `{"operation":"create","hub":{"scope":"top_level"}}` watches every top-level session except the Manager itself. The first notification lists them all; later ones report `new`, `needs_you`, `error` and `disappeared`. Each entry's `level`, `askPending`, `approvalPending` and `needsResponse` show what needs action. A `waiting` session finished its turn but has something that will wake it, so it needs nothing. If a notice says entries were dropped, read those sessions with `job_status`; after an interrupted stream or lost update, register the watch again for a full snapshot.

### Manager questions and fenced answers

When a session asks a question, the Manager can answer it with `delegate_send`. An answer is safe to give straight from the notice only if the notice is marked complete, not truncated and holds one question; otherwise the Manager reads the full questions first. Passing the question's `expected_ask_revision` and `expected_ask_boot_generation` makes the answer conditional: if the questions changed, the answer is refused with `ask-fence-mismatch` and nothing is consumed. An older session daemon that cannot do this refuses with `ask-fence-unsupported-on-daemon`; an unconditional answer is then the only option. The full rules are in [session questions](product/session-questions.md#fenced-answers-and-complete-pending-call-reads).

### Manager discovery, status and bounded reads

- `job_list` with `hub.mode: "discovery"` lists sessions and hosts, including offline ones. `"activity"` and `"tasks"` page through one session's delegates, jobs, watches or task list.
- `job_status` reads a session or job. `read_transcript` pages history and job output, and `model_list` reads a host's models.
- Results are bounded and say what they left out. Follow the returned `followUps` unchanged for the rest.

Saved history can be older than a running session. A missing freshness field means unknown, not current. See [serving facts](product/history-content.md#serving-facts-and-status-comparison).

### Start an independent worker from a Manager

`delegate` with `prompt` and `hub: {cwd, model, host?, watch: {events, completion}}`, plus an optional `reasoning_effort`, starts an ordinary top-level session on the Manager's hub or a named host. The watch is attached before the prompt is sent, so with `events: ["question","communicate"]` and `completion: true` the Manager hears about questions and the final result even with no browser open. Other delegate options, such as `name`, `isolation` and `sandbox`, are refused. The worker is not owned by the Manager and keeps running when the Manager's turn ends.

The result reports creation, watch and input separately. If input is uncertain, the Manager resends it to the same worker with the same `clientMutationId`. If creation itself is unknown, it must not create again; check for the worker first.

The Manager can also watch existing sessions, local or remote, with `job_watch` and `hub: {ref, events, completion}`. Attach the watch before sending input. A notification never answers a question by itself. If a completion watch cannot recover, it ends with a notice and does not guess.

## Apply human controls from a Manager

`session_control` does what you can do to a session by hand: `approval`, `resume`, `fork`, `clear`, `model`, `vision_model`, `reasoning_effort`, `compact`, `drain_queue`, `promote_queued`, `cancel_queued`, `rename`, `goal`, `human_notes`, `remove_url`, `archive`, `delete`, `pin`, `unpin` and `seen`. Only ended or confirmed-crashed local sessions can be deleted.

To stop work, `job_stop` takes a `hub.mode`:

| Mode | Stops |
| --- | --- |
| `interrupt` | the session's current turn |
| `delegate` | one delegate run; its child delegates keep going |
| `owned_delegate` | a delegate and everything under it |
| `job` | a shell job, and with `includeChildren` its immediate shell children |
| `shutdown`, `force_stop` | the session |

Watches are not cleared by a delegate or job stop. Sandbox approval of a delegated child stays with the root session, and approval raised by a live remote prompt has not been exercised end to end.

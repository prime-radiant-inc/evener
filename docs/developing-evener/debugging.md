# Debug a session

Write down what the user did, what they expected, and what they saw.
Record the build, host, session reference, and relevant turn or request
ID. Keep credentials, provider bodies, and private messages out of
reports. Preserve the failing state before restarting or retrying.

## Choose the evidence

Start with [`evener doctor`](../../cmd/evener-doctor/README.md).
Pass the session ID or transcript reference to each command below.
Use `--state-dir` for an isolated state directory. A session running the
[doctor skill](../../internal/bundled/skills/doctoring-evener/SKILL.md)
can call `doctor_evener` for structured results. The CLI's `--json`
option makes field names easy to compare.

| Symptom | First check | What decides the next step |
|---|---|---|
| An input disappeared | `mutations` | Match the turn mutation or initial turn as described below. Check rejection, queue, and held state. A missing receipt leaves delivery uncertain. Verify the effect before retrying. |
| The session looks busy after a reply | `transcript --format outline`, `jobs`, and `tree` | Compare the last turns and unfinished work with live `thread/read`. Check [mailbox ownership](../internals/architecture.md#ownership-and-mailboxes) if a parent stopped responding to a child. |
| A child seems to have vanished | `tree --observers` | Follow the child's transcript reference across project directories. Check [job status and reason](../internals/job-control.md#status-and-reason-model) for `runtime_lost` or `supervision_lost`. Check liveness separately. |
| A watch missed or repeated an event | `watches` | Several pending updates can coalesce. Exclude rows marked `end_notice` when counting condition matches. Compare delivered, dropped, evicted, and pending sends. Check `watches --self-loops` for drops caused by the depth limit. |
| A tool appears in prose | `transcript --count TOOL` | Check the recorded calls, then the corresponding results. A call can fail or a [hook](../hooks.md) can block it. |
| A response cuts off | `locate` and, if recorded, `apilog --json` | Open the transcript file returned by `locate`. Check `turn.response_finish_reason` on the assistant turn or, if empty responses exhausted retries, on the `TURN_FAILURE` entry. This works without API logging. With API logging, `calls[].finish_reason` shows recorded reasons for the latest 100 matching attempts. Check `calls_truncated` for omitted attempts. A saved draft can precede a failure. Output limits and interruptions can both leave incomplete tool arguments. |
| A turn is slow or expensive | `apilog --health` and `apilog --summary` | Use `apilog --json` to match calls to settlements by `attempt_group_id`. Check `final_attempt_count` where available and look for `calls_truncated` and `settlements.truncated` before counting rows. Compare [token counts](../internals/openai-spend-diagnostics.md), and [round timings](performance-profiling.md). For failures before a call, check [provider resolution](../internals/llm-provider-config-and-launch.md) or [Ollama setup](../ollama.md). |

Use `locate` to resolve the session. The [data model](../../internal/bundled/skills/doctoring-evener/references/data-model.md)
maps each artifact to its Go types. The [transcript](../tools/transcripts.md)
records semantic turns. The job and watch readers fold events into state.
The root's delegate journal tracks the stable tree. The optional API log
records attempts and settlements. A missing log cannot rule out an
attempt. Use the [failure guide](../../internal/bundled/skills/doctoring-evener/references/failure-modes.md)
to distinguish expected behavior from a defect.

### Match a request to its receipt

The AppWire envelope `id` pairs a reply with a request. The daemon
journals mutations under a separate ID.

- For `turn/start` and other direct turn mutations, match
  `params.clientMutationId` to `journal[].client_mutation_id`. In the
  browser outbox, a nonempty `payload.clientMutationId` takes precedence
  over the row ID.
- For the initial input in a local `thread/start`, the hub mints its
  own turn mutation ID. The client's creation ID identifies the request
  to create the session. Match `result.turn.id` to `journal[].stable_turn_id`
  when available. If you lack the reply, inspect the transcript and
  effects before considering a retry.

## Test one explanation at a time

1. **Reproduce the action.** Use an [isolated run](agentic-testing.md#setup-checklist).
   Check the browser origin and session reference. Identify the control,
   the conditions that enable it, and the request it should issue.
2. **Compare the live views.** Read the same session over AppWire. Match
   replies by request ID and mutations by the ID sent on the wire. A
   pending browser row alone cannot tell you whether the daemon accepted
   the input. Check the connection, current capabilities, and queue.
3. **Compare the durable record.** If the daemon accepted the input, look
   for the resulting turn, tool result, or job. Separate what the model
   proposed from what ran and what the user received. A later model
   explanation is a hypothesis. Resuming can append work with inherited
   permissions and limits. Keep experiments separate from the original.
4. **Probe the first discrepancy.** Predict an observation that would
   disprove your explanation. For example, if the click never reached
   the hub, its handler should see no request. Trace the request ID and
   branch at that boundary in a private test log. Check that the probe
   also sees a known good request. Rebuild and repeat the same action.
   Remove the probes before committing.
5. **Test the fix at the failing boundary.** If a control deliberately
   prevents the action, test the underlying behavior directly and correct
   the scenario. If the control blocks legitimate work, retain a browser
   case for the gate. Record which checks ran and which remain uncertain.

## Trace a failed evaluation

First check that the verifier ran to completion on the intended build
and inputs. Read each failing run through the chain of coordinator,
delegate, and reviewer. Find the first decision that diverged from
a passing run or the task requirements. Record who made it, the turn
ID, the choice, and the information available then. Two failures with
the same final error can have different causes.

Compare that point in a passing run. If an authorized follow-up would
help, ask the agent that made the choice which instructions and
constraints it saw. Ask the same question about the passing choice.
Test each explanation against the original record.

| Hypothesis | Comparison that tests it |
|---|---|
| Instructions conflict | Identify the two competing directions. Clarify their priority at the point of choice. |
| A delegate lacks context | Compare what the coordinator sent with the exact requirement the child needed. |
| A familiar approach displaced a task rule | Make the required reference or tool available at that step. Watch which one the agent actually uses. |
| Verification missed the requirement | Compare the agent's checks with the independent verifier's inputs, interface, and success criteria. |
| The workflow prevented correction | Check deadlines, ordering, and opportunities to try again. Look for a verifier reading unfinished output. |
| The task exceeds current capabilities | Try controlled changes to context, tools, and workflow before inferring this from repeated failures. |

Propose one change that would help another task with the same problem.
Define a success measure and a regression case before testing it.
Confirm the new instruction or tool reached the agent and changed the
decision. Report the comparison, remaining uncertainty, and evidence
references. An improved score alone cannot establish the cause.

## Rebuild the code that ran

The hub and the local `serve` daemon use the same `evener` executable in
the test harness. Replacing a file leaves existing processes running
their original code. For a fresh fixture, stop the old run and repeat
the setup after these steps.

| Change | What must pick it up |
|---|---|
| `agent/`, `server/`, or `cmd/evener/` daemon code | Rebuild `./cmd/evener` and start a new daemon from it. |
| `cmd/evener-hub/` Go code | Rebuild `./cmd/evener` and restart the test hub. Verify the new endpoint and boot ID. |
| `cmd/evener-hub/frontend/src/` | Run `make build-web` before compiling Go. The binary embeds `frontend/dist`. Restart the test hub and load its new origin. |
| `appwire/` protocol types | Run `make generate` and review the [protocol](../appwire-protocol.md), TypeScript, and Swift output. Rebuild affected clients, the web bundle, and the Go binary. Restart both processes. |

The web fixture builds the frontend and Go executable by default. If a
shared dependency install fails preflight, follow the [frontend
gates](frontend-gates.md). Running `npm ci` through a `node_modules`
symlink can erase another worktree's install.

For a recurring diagnosis, document the healthy case, the confirming
fields, and a counterexample in a [runbook](../../internal/bundled/skills/doctoring-evener/references/writing-runbooks.md).
Emit a [finding](../../internal/bundled/skills/doctoring-evener/references/finding-contract.md)
only for a confirmed problem. Follow the [repair guardrails](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md)
before changing the diagnostic tools.

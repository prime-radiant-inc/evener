# Answer the same question from two clients

Check whether the daemon refuses a second answer while the first
waits to run or already runs with the question closed. A refusal
must leave no second turn behind.

## Pre-state

Start with the controlled cases. These tests hold the timing fixed,
including the interval when the asking turn is still ending.

```bash
go test -count=1 ./agent -run '^Test(AStartThatCannotWaitIsRefused|AskAnswerStartAdmittedWhileAskTurnUnwinds|AskFenceAdmissionRefusesStalePair)$'
```

For the browser check, use a [disposable hub](../../docs/developing-evener/agentic-testing.md#use-another-provider)
with a tool-capable provider. Live use requires explicit opt-in
and test credentials. Use two separate disposable browser profiles.
Tabs in one profile can share an outbox. Sign in separately and
watch each tab's AppWire frames.

## Steps

1. [Start a session](../../docs/developing-evener/agentic-testing.md#starting-a-session-via-appwire)
   on the isolated hub. Ask the model to call `ask_user` once with
   the header **Database**, the options **Postgres** and **SQLite**,
   and no further work except to repeat your choice after you answer.
2. Call `thread/read` with the returned `ref` and `includeTurns: true`.
   Wait up to two minutes for `result.thread.status.type` to reach
   `awaiting` with `result.thread.evener.askPending` true. Check the
   successful call and both options. Save `result.thread.evener.instanceId`.
3. Open the session in both profiles. Select Postgres in one and
   SQLite in the other. Press **Send answers** as close together
   as possible. Record each `turn/start` request and its reply by
   ID. If a form disappeared before you could send, report a single
   submission and repeat with a fresh question.
4. Check the session again with `thread/read`. Compare the recorded
   user messages with the actual requests. Check the recap and
   pending messages in each profile after delivery settles.

For a protocol check without a browser, repeat steps 1 and 2 with
a fresh session. Use two [initialized connections](../../docs/developing-evener/agentic-testing.md#driving-appwire-directly-the-browser-free-lever)
to send `turn/start`. Substitute the reference and instance ID in
these parameters. Give the other connection its own mutation ID
and change the answer to Postgres. Send the second request while
the first answer runs.

```json
{
  "ref": "<ref>",
  "expectedInstanceId": "<instance>",
  "clientMutationId": "answer-sqlite-1",
  "input": [{"type": "text", "text": "[answers]\n1. [Database] → \"SQLite\""}]
}
```

## Expected

For a collision, one reply starts work. The other reports
`error.data.mutationOutcome` of `notAccepted`. Only the accepted
answer appears as a delivered user message. A refused mutation
that starts a turn fails this check. The [daemon](../../agent/session_client_mutation_queue.go)
records the rejection and drops the payload.

In the browser check, neither profile offers the resolved question
after it sees the delivered answer. In the profile that received a
refusal, check that you can recover the refused text. Leave it unsent.

## Sharp edges

- `agent/internal/admission/start.go#answersQuestion` recognizes
  `expectedAskRevision` or the exact first line `[answers]` in a
  text input. Ordinary follow-up text can wait behind another turn.
- While the asking turn ends with the question open, the daemon can
  accept an answer. After the answering turn finishes, a late reply
  without an ask revision can start another turn. The same instance
  can ask many questions. Two accepted requests alone cannot prove
  a collision. Reproduce with controlled timing.
- A form can close when the outbox saves an answer. Check the wire
  reply. A local save failure, a refusal, and an unknown outcome
  require different recovery. See [session questions](../../docs/product/session-questions.md).

## Cleanup

Close both test profiles. Shut down each test session with
`thread/shutdown`, wait for confirmation, and close the sockets.
Let the [hub owner](../../docs/developing-evener/agentic-testing.md#cleanup-recipe)
remove the run directory.

# web-queue-then-completes

Send one follow-up while the agent works. Check that the next turn
starts with the follow-up and delivers it once.

## Pre-state

Start a disposable hub from the repo root. The helper builds the web
app and runs a local fake provider. Keep its auth URL private. Set
`run` to the run directory it prints.

```bash
scripts/e2e/e2e-webui-turn-controls.sh --hold 15 --rounds 12
```

Open the printed URL and watch AppWire messages in the browser's
Network panel. In `/new` use the printed workspace, model
`fake/fake-test-model`, and the prompt `Read NOTES.md and keep working.`
Watch the rounds for this session in another terminal.

```bash
tail -f "$run/fakellm.log"
```

Use a fresh session for each case. For an active turn, wait for a held
round early in the run. Start with a working session, an empty queue,
and no pending messages, questions, or attachments. In `thread/read`
look for `thread.status.type` of `active` and check
`thread.evener.capabilities` for `queue` and `steer`. A client that
requests history should pass the session's `thread.evener.ref` as
`ref` and set `includeTurns` to `true`.

## Steps

1. In the **Message** textbox, type `QUEUE-ALPHA` and click **Send**.
   Note the `clientMutationId` of `turn/queue`. In `thread/queueChanged`
   look under `params.queue`. In a fresh `thread/read` response use
   `result.thread.evener.queue`. Match the ID in `clientMutationIds`
   to the corresponding text and entry ID in `texts` and `ids`.
2. Find the row in `[data-testid="pending-row-stack"]`. Check for
   **Steer now**, **Edit message**, and **Remove from queue**.
   Leave the message alone.
3. Watch the original turn finish and the next start. Wait for the
   session to settle. Reopen it and inspect the transcript and log.

## Expected

- The unchanged draft clears. One queued row shows the marker until
  the daemon takes the message. No model request in the first turn
  contains the marker.
- The queue empties. The next turn has one `userMessage` with the
  original marker and mutation ID. Its first model request contains
  the marker. The transcript shows one `user-message-item` with
  `data-opens-exchange="true"` for the follow-up. No pending copy or
  steering entry remains for it.

## Cleanup

Stop the log follower and run the helper against this run directory.

```bash
scripts/e2e/e2e-webui-turn-controls.sh --stop "$run"
```

## Sharp edges

The next turn can start without an observable idle gap. Count the
messages that open exchanges. History can also contain a turn with
only system content. Later requests repeat earlier history.

For missing controls check
`cmd/evener-hub/frontend/src/panes/session/transcript/messages/PendingRowStack.tsx`.
Actions need stable IDs (`:744-749`). Edit also needs recoverable
content and a row the user can edit (`:810-816`). Adding an image
or file disables Edit because the queue cannot restore its bytes.

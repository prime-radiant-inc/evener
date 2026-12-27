# web-steer-success-reconciles

Follow a human steer from local storage through acceptance to the
recorded transcript. Check that the pending copy disappears.

## Pre-state

Use the [active turn setup](web-queue-then-completes.md#pre-state).
Keep the queue empty and use plain text.

## Steps

1. In **Message**, type `JOIN-ALPHA`. Click **Steer** during a held
   round. Record the `clientMutationId` of `turn/steer`.
2. Watch `[data-testid="pending-row-stack"]` and the transcript as
   the step finishes. Inspect the next model request.
3. Reopen the session. Match the marker and mutation ID in history.

## Expected

- After the local write, a row can show **Waiting to send** or
  **Sending**. A pending steer during an active native turn can show
  **Delivers when this step finishes**. **Delivering** can appear
  before the matching item reaches history. Fast runs can skip visible
  stages. The unchanged draft clears.
- A subsequent request in the turn contains the marker. History has
  one `steering` item from `user` for that ID. The pending copy
  disappears. Outside the stack, find exactly one `user-message-item`
  with that marker and no `data-opens-exchange`. The daemon's
  `steering-item` is the wrong selector for a human steer.

## Cleanup

Follow the [helper cleanup](web-queue-then-completes.md#cleanup).

## Sharp edges

A held model round leaves time to press Steer. The daemon can still
acknowledge it immediately. If the row goes by too fast, run
the component and store checks under `cmd/evener-hub/frontend`.

```bash
d=src/panes/session
./node_modules/.bin/vitest run --maxWorkers=2 \
  "$d/composer/queue/pendingTurnsStore.test.ts" \
  "$d/composer/Composer.submit.test.tsx" \
  "$d/transcript/messages/PendingRowStack.test.tsx"
```

Hold the transport response to check the pending state after commit.
Then supply an accepted receipt before the recorded item. A receipt
can settle the transport while the message still awaits delivery.
Check `src/panes/session/pending/pendingMessageCaption.ts` for the
steering caption (`:45-53`). The stack passes the merged state to
that function in `src/panes/session/transcript/messages/PendingRowStack.tsx`
(`:710` and `:1052`). Avoid a fixed delay or a same-click
render assertion.

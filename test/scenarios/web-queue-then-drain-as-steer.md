# web-queue-then-drain-as-steer

Compare steering with the whole queue and promoting a single message.

## Pre-state

Use the [active turn setup](web-queue-then-completes.md#pre-state).
Keep other clients out of the session. Use plain text only.

## Steps

1. During a held round, send `DRAIN-A`, `DRAIN-B`, and `DRAIN-C`
   separately with **Send**. After each, wait for the queue update.
   Save the three entry IDs, mutation IDs, and final queue revision.
2. Type `DRAIN-D`. Click the composer's **Steer** button.
   Inspect `turn/drainAsSteer`, the reply, the transcript, and the next
   model request. Let the session finish.
3. In a fresh active session, queue `ONE-A` and `ONE-B` as in step 1.
   Click **Steer now** on the second row. Check which row remains,
   then click **Remove from queue** on that row before the turn ends.

## Expected

- The drain sends the observed `expectedQueueRevision` and the draft.
  Its `receipt.consumedClientMutationIds` names all three queued
  mutations. Both the draft and queue clear. One `steering` item with
  `source` set to `user` carries the drain's mutation ID and the four
  markers in order, separated by blank lines. A subsequent request in
  this turn carries them. None starts another turn.
- The row action calls `turn/promoteQueuedAsSteer` with `expectedEntryId`
  for `ONE-B`. Only `ONE-B` reaches the agent. `ONE-A` stays queued
  until the removal.

## Cleanup

Follow the [helper cleanup](web-queue-then-completes.md#cleanup).

## Sharp edges

For a conflict check, use an AppWire test client in a separate run.
Before draining, send `turn/drainAsSteer` with `ref`, the live
`expectedInstanceId`, a new `clientMutationId`, and the revision
from **before** the last enqueue as `expectedQueueRevision`.
Expect `queue revision changed`, outcome `notAccepted`, and all
three entries intact. Read the queue again before deciding what to
send. A new decision needs a new mutation ID.

See [prepareDrainAsSteerInput and preparePromoteQueuedInput](../../agent/session_client_mutation_input.go).
The revision protects a choice over the whole queue. An entry ID
protects a choice of one row even if its index changes. Run these
checks away from the last step so the turn stays open for delivery.

# enter-to-send-toggle-composer

Check that the session composer picks up a change to **Enter sends**
without a reload.

## Pre-state

Use the [active turn setup](web-queue-then-completes.md#pre-state).
Record **Settings → Input & shortcuts → Enter sends** and turn it off.
Use the **Message** textbox. Close any suggestions and finish any
input method composition. Use no attachments.

## Steps

1. Type `OFF-A`, press Enter, and type `OFF-B`. Press Shift+Enter
   while the turn is active and the queue empty. Check the request.
2. Turn **Enter sends** on. Return to the same session without
   reloading. Type `ON-A`, press Shift+Enter, and type `ON-B`.
   Press Enter while the agent is working.
3. Try Cmd+Enter or Ctrl+Enter with each setting and a fresh marker
   each time. Check **Send** too. For the **Steer** button check,
   use an active turn with an empty queue and a plain text draft.
   Start a fresh session if necessary.

## Expected

| Enter sends | Enter | Shift+Enter | Cmd+Enter or Ctrl+Enter |
| --- | --- | --- | --- |
| Off (default) | New line | Steer | Send |
| On | Send | New line | Send |

The first two-line draft goes through `turn/steer`. The second goes
through `turn/queue`. A newline alone sends nothing. The buttons
keep their actions with either setting. In an idle session ready
for new work, Send starts a turn.

## Cleanup

Restore **Enter sends** and follow the
[helper cleanup](web-queue-then-completes.md#cleanup).

## Sharp edges

In `cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx`,
check the input method guard (`:1334-1339`), the submit shortcut
(`:1340-1344`), and the live preference read (`:1345-1356`).
Steer can [drain the queue](web-queue-then-drain-as-steer.md) or
[refuse an idle turn](web-steer-no-active-turn-guard.md).

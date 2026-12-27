# web-steer-no-active-turn-guard

Check that the keyboard shortcut refuses to steer an idle session.

## Pre-state

Use the [disposable hub](web-queue-then-completes.md#pre-state).
Let the turn finish normally. Wait for `thread.status.type` of
`idle`, an empty queue, and no pending messages. Record **Settings →
Input & shortcuts → Enter sends** and turn it off.

## Steps

1. Type `IDLE-CHECK` in **Message**. Keep suggestions closed.
2. Watch the browser's outgoing AppWire messages and press Shift+Enter.
3. Check the toast, the draft, the pending stack, and the session.

## Expected

The browser reports `Steer failed: no active turn`. The draft stays
intact. No turn mutation leaves the browser, no message appears in
the stack, and the session stays idle.

## Cleanup

Clear the draft, restore **Enter sends**, and follow the
[helper cleanup](web-queue-then-completes.md#cleanup).

## Sharp edges

A native session can still advertise `evener.capabilities.steer`
when idle. A direct `turn/steer` can start a turn. This check tests
the browser guard. In `cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx`
the shortcut selects a route (`:1291-1300`) and checks live readiness
(`:1301-1312`) even without a visible Steer button. A parked queue
or attachment would exercise the drain route.

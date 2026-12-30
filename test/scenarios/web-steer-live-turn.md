# web-steer-live-turn

Deliver two distinct corrections during one active turn. Exercise both
the Steer button and `/steer` in the web composer. Check what the next
model request actually carries.

## Pre-state

From the repo root, start a disposable hub with its own workspace,
browser bundle, and local fake provider. Keep its auth URL private.
Set `run` to the printed run directory for log inspection and cleanup.

```bash
scripts/e2e/e2e-webui-turn-controls.sh --hold 15 --rounds 12
```

Open the printed URL. On `/new` use the printed workspace,
`fake/fake-test-model`, and the suggested prompt to read NOTES.md.
Watch the round numbers for this session in a separate terminal.

```bash
tail -f "$run/fakellm.log"
```

## Steps

1. Wait for a held round early in the turn. In the browser, confirm
   the session is working. Check `thread/read` if necessary. Look for
   `status.type` of `active` and `evener.capabilities.steer`. Keep
   the queue empty. Use no attachments, skills, or command chips.
2. Focus the **Message** textbox in `[data-testid="composer-input-card"]`.
   Type `Use STEER-ALPHA for this pass.` and click
   `[data-testid="composer-steer"]`. Observe the pending stack and
   transcript, then wait for another model request containing the text.
3. Watch the browser's outgoing AppWire frames. During another held
   round, open the keyboard palette (`Cmd+K` or
   `Ctrl+K` by default). Type `/steer Use STEER-BETA now.` and choose
   **Continue in the composer**. Check the draft. Before pressing
   **Send**, verify that the browser sent no `turn/steer`, `turn/start`,
   or `turn/queue` for this correction. A quiet provider log alone
   can't establish that. Press **Send** and check for `turn/steer`
   carrying `STEER-BETA`.
4. Check the next rounds for the second correction. Wait for the turn
   to end. Reopen the session and check both entries.

## Expected

- Both paths submit `turn/steer`. A pending message can appear in
  `[data-testid="pending-row-stack"]` before the notification arrives.
  Observe this in a component test with a held response if the UI
  settles too fast. The provider delay holds a model round open. It
  does not delay acknowledgment of steering.
- The unchanged draft clears. After reconciliation the pending copy
  disappears. Each human steer appears once in the transcript as a
  `user-message-item` without `data-opens-exchange`. Exclude pending
  rows when counting. The messages belong to the running turn.
- A subsequent request in the same turn contains each marker. Inspect
  the first occurrence of each in the log. Later requests repeat
  history. The fake provider reads files and returns a fixed reply,
  so wording in its reply cannot establish delivery.

## Cleanup

Stop the log follower. Run the helper against this run directory.

```bash
scripts/e2e/e2e-webui-turn-controls.sh --stop "$run"
```

## Sharp edges

Expand the editor before looking for the inline button. A folded card
can hide Steer. The [control rules](../../appwire-client/typescript/submitRouting.ts)
check status and capability. `activeTurnId` describes the transcript
row. If the turn ends too soon, start another and repeat the affected
step. A typed `/steer` against an idle session should report a refusal.

If the wrong method runs, inspect `appwire-client/typescript/submitRouting.ts`.
The route (`:40-50`) selects drain for a queue or staged attachment.
Check permission to steer (`:194-196`) separately from permission to
drain (`:198-204`). See [queue and drain](web-queue-then-drain-as-steer.md). Shift+Enter
invokes the button action when Enter to send is off and no menu or
input method consumes the key. With Enter to send on it adds a newline.

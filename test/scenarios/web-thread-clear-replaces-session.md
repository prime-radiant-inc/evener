# web-thread-clear-replaces-session

Clear a disposable session through the browser. Prove that the
replacement can take a new turn under the same session ref.

## Pre-state

Start the local test harness from the repo root. Save the run directory
as `run`. Keep the printed authentication URL private.

```bash
scripts/e2e/e2e-webui-turn-controls.sh --hold 0 --rounds 1
```

Use a wide desktop pane. Open the printed URL and navigate to `/new`.
Choose the printed workspace and `fake/fake-test-model`.

## Steps

1. Start the session with `INITIAL-CLEAR-MARKER`. Wait for the fake
   provider to finish the turn. Check for the marker in the **user**
   message. The fake provider sends a fixed reply.
2. Decode the session ref in the route once (`local%3A…` becomes
   `local:…`). Compare it with the sidebar entry. Make an authenticated
   AppWire `thread/read` with that `ref` and `includeTurns: false`.
   Record `thread.evener.ref` and `thread.evener.instanceId`. Check that
   the session is idle, supports clear, and has no pending work.
3. Watch the browser's outgoing AppWire frames. With an empty
   composer, open the command palette (`Cmd+K` or `Ctrl+K` by default).
   Type `/clear` and choose **Continue in the composer**. Verify the
   draft and the unchanged transcript. Before submitting, check
   that the browser sent no `thread/clear` or `turn/start` for this
   action. Submit `/clear` from that composer. Check the outgoing
   `thread/clear` request and wait for it to settle
   without navigating or reloading.
4. Check the active transcript, session route, and sidebar. Repeat
   `thread/read` on the original ref and compare instance IDs.
5. In the same pane send `AFTER-CLEAR-MARKER`. Wait for a reply.
   Check the new request in `$run/fakellm.log`. Reload and check the
   active transcript again.

## Expected

- The session retains its qualified ref. No new session with the
  replacement instance ID appears in the sidebar. Both instance IDs
  are nonempty and differ.
- The active transcript loses the initial marker. The follow-up
  reaches the fake provider and the replacement displays the reply.
  Only the second marker appears in the active transcript after reload.
  A cleared pane alone cannot prove that the browser rebound to the
  new instance.

## Cleanup

```bash
scripts/e2e/e2e-webui-turn-controls.sh --stop "$run"
```

## Sharp edges

Run this only on the disposable session. A busy session can refuse
the action. In `server/appwire_thread_clear.go`, check the reasons for
refusal (`:222-228`) before diagnosing a replacement failure. Compare
the receipt's instance ID (`:230-243`) with the fresh thread read. The fake provider log retains
the earlier request even after the browser clears the transcript.

# Set a goal in the browser and verify the result

Check that the desktop command palette sets a goal once, the
conversation shows progress, and the work matches the objective.

## Pre-state

Run the capability, transcript, and composer checks from the
repository root. Verify that the intended tests ran.

```bash
go test -v -count=1 ./cmd/evener-hub -run '^TestHubRPCCapabilityGatedActionsRejectBeforeReachingSource$'
go test -v -count=1 ./internal/apptranscript -run '^TestGoalContinuationSavedProjection$'
(cd cmd/evener-hub/frontend && npm run test:unit -- /CurrentWork.test.tsx /transcriptVisibility.test.ts)
```

Use a [disposable hub](../../docs/developing-evener/agentic-testing.md#use-another-provider)
and an [empty working directory](../../docs/developing-evener/agentic-testing.md#hermetic-workdir-per-scenario).
Use a tool-capable test model with permission to write in that
directory. Live calls require explicit opt-in and test credentials.
Keep the owning shell open and use a fresh desktop browser profile.

## Steps

1. [Start a native Evener session](../../docs/developing-evener/agentic-testing.md#starting-a-session-via-appwire)
   with `input: []`. Save the returned reference. Use `thread/read`
   with `ref` and `includeTurns: true`. Check for `idle` in
   `result.thread.status.type` and `true` in
   `result.thread.evener.capabilities.goal`.
2. [Sign in](../../docs/developing-evener/agentic-testing.md#authenticated-navigation).
   Open the session, verify the hub port and reference, and watch
   the tab's AppWire frames. Open the palette with `Cmd+K` on macOS
   or `Ctrl+K` on Linux. Choose **Set session goal**. Enter this
   objective and submit once.

> Write the number 7 to seed.txt. Read it back and write twice
> its value to double.txt. Verify both files and mark the goal
> complete. Work only in this directory.

3. Match the `goal/set` request and response by ID. Check the
   reference and objective. A successful `result.started` of
   `false` means the loop did not start immediately. Check the
   goal itself before assuming a failure. Do not set it again.
4. Compare the desktop goal row (`current-work-goal`) with
   `result.thread.evener.goal` from fresh reads. Check the
   objective and the status in `current-work-goal-status`.
   Watch for `evener/goal/updated` on the subscribed connection.
   A fast run can finish between reads.
5. Allow up to four minutes for `complete` or `blocked` and for the
   turn to settle. Record the last read and any errors on timeout.
   From the owning shell, check the files in the session's working
   directory.

```bash
if ! value=$(cat "$tmpdir/seed.txt") || [[ $value != 7 ]]; then
  echo "FAIL seed.txt should contain 7" >&2
fi
if ! value=$(cat "$tmpdir/double.txt") || [[ $value != 14 ]]; then
  echo "FAIL double.txt should contain 14" >&2
fi
```

## Expected

The goal should finish as `complete` with both files correct.
The desktop row reads **Active**, **Complete**, or **Blocked** for
the corresponding wire state. Read `iterations` from the goal
object. Zero is possible even on success.

For a recorded [goal continuation](../../agent/session_lifecycle.go),
look for a `systemMessage` with description `Goal` and a short
marker such as `Continuing toward:` followed by the objective.
Check the corresponding `system-notice-line` on the page. Open
grouped notices and scroll the turn into view if necessary.
Fail if the continuation notice shows the full instructions sent
to the model. A silent resumption of the same delivered objective
can skip the marker. Use the saved projection test to cover the
marker if the live run has none.

If the session reports `blocked` or times out, inspect the tool
results, approval requests, and transcript before blaming the goal
loop. Verify the files even when the request succeeded.

## Cleanup

If the goal remains active, clear it with `goal/set` using the
same reference and an empty `objective`. Stop any remaining turn.
Close the profile, send `thread/shutdown`, wait for confirmation,
and close the socket. Follow the [cleanup recipe](../../docs/developing-evener/agentic-testing.md#cleanup-recipe).

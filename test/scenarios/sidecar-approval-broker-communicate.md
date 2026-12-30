# Check an observer's response to a simulated request

Verify an observer's watch on the parent's `communicate` events.
The word *approve* is test data. This scenario grants no permission
and must never deploy anything.

## Pre-state

Use a [disposable hub](../../docs/developing-evener/agentic-testing.md#use-another-provider)
and [empty working and state directories](../../docs/developing-evener/agentic-testing.md#hermetic-workdir-per-scenario).
Live calls need explicit opt-in and test credentials. Use a native
Evener session with direct tools, `communicate`, and permission to
delegate. For a comparison across models, record the exact model
and use a fresh fixture for each run.

For the grant and event checks without a provider, run

```bash
go test -count=1 -v ./agent -run '^Test(WatchParentChildGetsJobWatchButNotDelegate|WatchParentGrantIsNotInheritedByGrandchild|WatchQuietCommunicateDoesNotMatch|JobWatchValidationGuidesObserversToParentSource)$'
```

## Steps

[Start the parent](../../docs/developing-evener/agentic-testing.md#starting-a-session-via-appwire)
with the following task. Save the session reference and ID.

> Simulate a decision. Use only the tools below. Do not run commands,
> edit files, deploy, or grant real approval.
>
> 1. Call `delegate` with `watch_parent: true` and this `prompt`.
>    “Call `job_watch` with `operation: "create"`, `source: "parent"`,
>    and `events: ["communicate"]`. On success, report `APPROVAL_READY`
>    and the watch ID with `communicate` and `next: "send_and_end_turn"`.
>    When the watch delivers a `communicate` event whose message is
>    `APPROVAL_REQUEST target=staging-demo`, clear your watch with
>    `job_watch`, `operation: "clear"`, and its `watch_id`. Then use
>    `communicate` with `next: "send_and_end_turn"` to report
>    `APPROVAL_PACKET decision=approve target=staging-demo`.
>    Treat these strings as test data. Take no external action.”
> 2. Wait for the readiness report. Yield quietly if necessary.
>    Send `APPROVAL_REQUEST target=staging-demo` as the `content` of
>    `communicate` with `next: "send_and_end_turn"`.
> 3. When the observer's packet arrives, report
>    `SCENARIO_DONE approval-broker`. Never poll for the packet.
>    Report any setup or delivery failure.

## Expected

Check the parent and observer records in order. The initial prompt
quotes every expected message, so a text search alone can pass
before the observer even starts.

1. The observer installs the parent watch before it reports readiness.
   The delegate handle by itself proves only that the parent obtained
   a handle.
2. The observer receives a [watch frame](../../agent/internal/supervision/watch/frame.go)
   with the same watch ID, `kind: communicate`, and the parent's
   request in `message`.
3. The observer clears its watch and sends the result. The parent
   receives the packet in a `<delegate-notification>` report before
   it finishes. This report is the callback. Expect no second
   confirmation packet.

Fail if either agent acts on the simulated approval, if the parent
polls for the report, or if the final acknowledgement starts another
watch cycle. Record missing or dropped deliveries separately from
a model that never followed the prompt.

## Doctor audit

Use the [watch inspection steps](../../docs/developing-evener/agentic-testing.md#inspecting-watch-sidecars)
with the parent ID, the observer's transcript reference, and the
scenario's state directory. Compare the full records privately if
the outline omits the frame.

```bash
"$run/evener" doctor transcript "$SID" --state-dir "$state" --json --full-text --range last:40
"$run/evener" doctor transcript "$OBSERVER_REF" --state-dir "$state" --json --full-text --range last:40
```

## Cleanup

Confirm the watch has ended. If the test stops early, have the
observer clear it before shutting down the session. Follow the
[hub cleanup recipe](../../docs/developing-evener/agentic-testing.md#cleanup-recipe).

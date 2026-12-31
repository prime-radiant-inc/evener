# Follow a reply request from the daemon to the browser

Check that a request for a written answer enters **Needs you** and
that a reply clears it. Compare an interrupted turn. For the choice
form and desktop alerts, use the [cross-session check](ask-cross-session-notify.md).

## Pre-state

Start with the deterministic checks from the repository root.
Verify that the intended tests ran.

```bash
go test -v -count=1 ./agent -run '^Test(AwaitAnswerRootTurnEntersAwaiting$|AwaitAnswerClearedByUserInputAndAnsweredTurnLink$|WireState_|ProcessInput_InterruptStaysIdle|ProcessInput_NextInputClearsAwaiting|SettleGoalOnIdle_)'
go test -v -count=1 ./cmd/evener-hub/internal/hubcore -run '^Test(DeriveAttention|AttentionWatcher)'
(cd cmd/evener-hub/frontend && npm run test:unit -- /notifications/ /notifications.test.tsx)
```

For the browser check, follow the [setup checklist](../../docs/developing-evener/agentic-testing.md#setup-checklist).
Use a fresh disposable hub, one desktop browser profile, and a
provider that supports `communicate`. Live calls require explicit
opt-in and test credentials. Keep other work off the hub.
Keep the page viewport at least 900 CSS pixels wide for the desktop
sidebar. Undock DevTools if it narrows the page below that width.

## Steps

1. [Start a session](../../docs/developing-evener/agentic-testing.md#starting-a-session-via-appwire)
   with `input: []`. Save the returned `ref`. Call `thread/read` with
   that reference and `includeTurns: true`. Save
   `result.thread.evener.instanceId`. Check that the session is idle.
2. [Sign in](../../docs/developing-evener/agentic-testing.md#authenticated-navigation)
   and open that session in the tab. Open **Settings → Preferences →
   Notifications**. Check that **Title bar count** starts on and turn
   on **Browser tab indicator**. Return to the session. Verify its
   reference and check that the title has no count. Watch the tab's
   AppWire frames.
3. Send [`turn/start`](../../docs/developing-evener/agentic-testing.md#session-operations)
   with the reference, the current `expectedInstanceId`, a fresh
   `clientMutationId`, and the following text input.

> Use communicate with next="send_and_await_answer" to ask which
> color to use. When I answer, repeat the color once and finish.
> Make no changes.

4. Allow two minutes for `thread/read` to show `result.thread.status.type`
   of `awaiting`. Check `result.thread.evener.awaitingAnswer` is
   true and `askPending` is absent or false. Verify the tool call.
   If the model used a different action, report the unmet precondition.
5. Compare the [navigation reads](#compare-navigation) and tab
   indicators below. Leave the session open and confirm that
   viewing it alone leaves the request pending.
6. Type `Indigo` in the ordinary message box and press **Send**.
   Check the `turn/start` reply and the next read. Verify that
   the transcript contains the delivered answer. Allow two minutes
   for the model to finish normally. Compare navigation again.

## Compare navigation

Send each object as the parameters of `evener/navigation/read`.
Allow up to 30 seconds for the hub and tab to catch up after a
stable change. Record any timeout and the first point of disagreement.

```json
{"representationVersion":3,"resource":"manifest"}
```

```json
{"representationVersion":3,"resource":"section","section":"needs_you","offset":0,"limit":50}
```

Read `result.data.metadata.attentionSummary` in the manifest.
In the section, match the `session` entity in `result.data.entities`
by `value.ref`. Inspect the tab's `evener/attention/changed` frames,
the title, and the decoded URL of `link[rel="icon"]`.

| Check | Asking for a reply | Finished after the reply |
| --- | --- | --- |
| Thread | `awaiting` with `awaitingAnswer` | `idle` with both request flags false or absent |
| Needs you | Session present with `value.awaiting_answer` true | Session absent |
| Manifest | `needsYou` 1, `error` 0 | Both zero |
| Sidebar | Row under **Needs you**, without a repeated status dot | Leaves that band |
| Title | Starts with `(1)` | No count |
| Tab icon | Amber dot (`#e0af68`) | Plain circle |

Select **All** and expand **Needs you** in Sessions. Match
`data-session-ref` to the saved reference and hover the session title.
The card should read **Waiting for you**. Open the project to check
the **Needs you** status image on the same session there. After the
reply, the session can still appear elsewhere in the sidebar.

An active turn can start before it consumes the answer. A brief
blue dot on the browser tab during work is consistent with that transition. If the
model asked again, inspect the new call before diagnosing a stale
request.

## Interrupt a fresh turn

Use another empty session. Start an ordinary text turn, then
send `turn/interrupt` while it is active and before it asks a
question. Supply its `ref`, current `expectedInstanceId`, and a
new `clientMutationId`. If the turn finished first, repeat with
a slower response. Check the receipt's `turnId` against the
interrupted turn in `thread/read`. Once settled, expect `idle`,
no pending request, and the final column above. Polling alone
cannot rule out a transient state. Use the interruption test for
the runtime check.

## Cleanup

Close the disposable profile. Send `thread/shutdown` for each
session, wait for confirmation, and close the socket. Follow the
[owner's cleanup recipe](../../docs/developing-evener/agentic-testing.md#cleanup-recipe).

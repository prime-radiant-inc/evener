# Compare session status across the sidebar and AppWire

Check two reasons for **Needs you**. The hover card distinguishes
a question form from a request for a written reply. Every
navigation copy of the session should agree on which one it needs.

## Pre-state

From the repository root, check the hub's attention rules, the
agreement between Live and project rows, and the installed client's
status labels. Verify the test names in the output.

```bash
go test -count=1 -v ./hubapi -run '^Test(Attention|Needs)'
go test -count=1 -v ./cmd/evener-hub/internal/hubcore -run '^TestBuildTree_LiveAndProjectRowsAgree'
(cd cmd/evener-hub/frontend && npm run test:unit -- /railSessionState.test.ts /sessionStatus.test.ts /RailRow.test.tsx)
```

For the browser check, use a [fresh hub](../../docs/developing-evener/agentic-testing.md#use-another-provider),
a desktop test profile, and a tool-capable provider. Obtain explicit
opt-in and test credentials for live calls. Keep the hub small enough
for each navigation list to fit on the first page.

## Steps

1. [Start two sessions](../../docs/developing-evener/agentic-testing.md#starting-a-session-via-appwire)
   in separate disposable directories. In one, ask the model to
   request a color through `communicate` with
   `next="send_and_await_answer"`. In the other, ask it to call
   `ask_user` with a choice between blue and green.
2. Read each with `thread/read`, its `ref`, and `includeTurns: true`.
   Allow up to two minutes for both to reach `awaiting`. Check
   `result.thread.evener.awaitingAnswer` on the first and
   `result.thread.evener.askPending` on the second. Confirm the
   calls. If a model chose another action, report the unmet
   precondition.
3. [Read navigation snapshots](../../docs/developing-evener/agentic-testing.md#driving-appwire-directly-the-browser-free-lever)
   using `evener/navigation/read` with `representationVersion: 3`.
   Read both `live` and `needs_you` sections. For each session,
   read `location` with its reference. If `result.data.metadata`
   includes `project_key`, pass it as `projectKey` to a `project`
   read. Include `catalog` when present. If you pinned either
   session, also check its `pin_section`.
4. In each snapshot, inspect `result.data.entities`. Match entities
   of kind `session` by `value.ref`. Compare `value.state`,
   `value.ask_pending`, and `value.awaiting_answer` after the rows
   settle. Treat an omitted flag as false. If a session changes
   between reads, take fresh snapshots before comparing them.
5. [Sign in](../../docs/developing-evener/agentic-testing.md#authenticated-navigation).
   Select **All** and expand **Needs you**. Find both sessions.
   Hover `rail-row-title` and inspect the associated card. The group
   identifies the status, so these rows omit the blue dot.
6. Expand the corresponding project or pinned group. Match copies by
   `data-session-ref`. In these rows, check the accessible name of
   the image in `rail-row-signal` and compare each hover card again.

## Expected

Both sessions appear in the live navigation data and under **Needs you**. Every matching entity
reports `awaiting`. The compact signal and detailed labels serve
different purposes.

| Request | `ask_pending` | `awaiting_answer` | Signal | Hover card |
| --- | --- | --- | --- | --- |
| Written reply | false | true | Needs you | Waiting for you |
| Question form | true | false | Needs you | Question waiting |

A missing session, inconsistent copies, or a wrong label fails this
check. Record where the disagreement begins. The number of mounted
rows depends on which groups are visible.

## Sharp edges

A plain final reply normally leaves the session idle. A legacy
`awaiting` with no question, reply request, or approval also needs
no action. Use the [client vocabulary tests](../../appwire-client/typescript/railSessionState.test.ts)
to check other labels, including **Failed** for `errored`. A
rejected launch cannot establish a running session's failure state.

## Cleanup

Close the profile. Send `thread/shutdown` for both sessions and
wait for confirmation. Close the socket and follow the
[cleanup recipe](../../docs/developing-evener/agentic-testing.md#cleanup-recipe).

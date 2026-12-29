# web-reasoning-effort-control

Check the web effort picker and `/reasoning-effort` after a live
change and after opening a session in a fresh tab.

## Pre-state

Use an idle, disposable native session with a reasoning model that
offers at least two tiers. Use an isolated hub with a built web app.
Record its session ref. From an authenticated AppWire client, read
`thread/read` with `includeTurns: false`. Inspect the model and the
[Evener fields](../../appwire/types_thread.go) for `supportsReasoning`,
`reasoningEffortLevels`, `reasoningEffort`, and `defaultReasoningEffort`.
For the negative check, use a model without reasoning or listed levels.

## Steps

1. Open the session in a wide desktop pane. Check the controls at
   rest. Stay out of question and approval flows.
   Find the **Reasoning effort** select under `status-row-effort`
   beside the model. Inspect its option values and the current value.
2. Choose a different tier. Check `thread/reasoning-effort/set` and
   wait for `thread/reasoning-effort/changed`. Compare the updated
   control with a fresh thread read without reloading the page.
3. With an empty draft and no attachments or chips, type
   `/reasoning-effort high`. Substitute an offered tier that differs
   from the one in step 2. Submit from the composer. Check that both
   the picker and a fresh `thread/read` show the new tier. Try an
   unknown value and check that the browser reports the error and
   retains the draft. Remove the test text.
4. Open the same session in a fresh tab. Wait for hydration. Check
   the model and effort before making another change.
5. Submit `/reasoning-effort` alone to restore the default. Check
   the unset value and readout. On the model without reasoning or
   listed levels, verify that the select is absent.

## Expected

- The native select has value `""` for the default. The remaining
  options preserve the model's order, including `none` where listed.
  An explicit current value missing from the list still appears,
  at its rank when known. For a reasoning model without listed
  levels, expect `minimal`, `low`, `medium`, and `high` as the base
  choices in both the picker and command.
- The changed tier survives a fresh attachment. Check `model-switch-value`
  and `status-row-effort-value` in the same pane. The latter is a
  visual readout. Use the labelled select for accessibility checks.
- With the default selected, the closed control shows the resolved
  level or **Effort** if unknown. Open the picker. The inherited option
  must be distinct from pinning the same value, including `none`.
  The label for `none` depends on whether the model lists it.
- To trace a mismatch in `appwire-client/typescript/reasoningEffort.ts`,
  compare `effortReadout` with `effortDefaultLabel`. Check the option
  values in `effortOptionLevels` and the fallback list in `sessionEffortLevels`.
- With reasoning off and no levels, the effort control is absent.
  The command has no valid choices.

## Cleanup

Close the tabs and shut down only the disposable test sessions and hub.

## Sharp edges

The command palette can transfer a slash query into the composer.
The user submits it there. Use the select to inspect offered choices.
The [status row](../../cmd/evener-hub/frontend/src/panes/session/chrome/StatusRow.tsx)
uses a supplied list even if the reasoning flag is false. The
[command](../../cmd/evener-hub/frontend/src/shell/palette/commands.ts)
checks the flag first. Inspect both fields before diagnosing a mismatch.

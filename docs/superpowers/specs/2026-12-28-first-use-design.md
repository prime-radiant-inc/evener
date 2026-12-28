# First-use fixes

A new user should know where Evener runs and what happened to each choice. Keep the existing browser, session, and provider workflows.

## Provider setup

- A successful credential check returns `no_usable_models` when the account's authoritative roster offers no usable models. The client explains that the credentials work and the plan needs checking. It does not display provider output, finish guided Copilot setup, or offer a bypass. Providers that allow manually configured models keep their existing fallback behavior. A provider without a check still returns `unsupported`.
- A model switch saves immediately. The switch shows success; failure restores the saved state and shows an inline error. Do not add success notices or an autosave line. Keep model refresh results clear of the connection editor controls. Save still applies to separate edits.
- Verify two reports independently: removing the default model loses other live models, and quick saves can undo each other. Fix only reproduced causes. A visibility change must preserve unrelated live models for the same listing request, while a change of credentials or endpoint must not reuse another account’s data. Completed switches on different rows must agree with persisted settings.

## First session

- Give demo summaries and threads consistent creation and activity times. A comparable pair sorts differently on each setting in Live and in Projects. Leave production ordering and the independent view preferences alone.
- Before the user chooses a directory, Access prompts for one. Reserve the resolving state for an actual lookup. Keep existing permissions and recovery behavior.
- Show the browser and link the interactive demo in the README. Explain the installed executable, starting the hub, using the private link, provider and harness choices, and sending the tutorial prompt in `evener-first-task`. Document existing model switching, defaults, context usage and shortcuts where users look for them.

## Boundaries and evidence

Exercise the hub and clients offline, including failures, retries, and conflicting results. Check the demo and editor in a browser and verify the tutorial against the documented commands. Do not infer a particular account’s entitlements or a cause for a transcript jump without reproduction. Exclude new packaging, pins, native window behavior, desktop launch flags, and token breakdowns.

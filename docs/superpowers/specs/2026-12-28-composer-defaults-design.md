# Model and effort in the web composer

## Agreed behavior

Closed controls show the values a session will use, for example `gpt-6.3-astra ▾ · high ▾`. Only the open menu marks inheritance: `✓ high (default)` follows the model, while `high` pins that level. Changing models updates an inherited effort and leaves a valid pinned choice alone.

Use the winning explicit selection first, then the launch configuration, then the selected model’s default. Displaying a value never writes a draft setting or adds an override to `thread/start`. Preserve the meaning of explicit `none`.

Show `Provider decides` only when the provider chooses the effort without disclosing a level. A pending or failed lookup gives no such evidence. Use neutral control names until values resolve. Keep the existing unsupported-effort behavior. When the hub confirms there is no model, keep `Choose a model` and disable submission.

## Approved catalog contract

New session already reads `model/list`. Add an optional `defaultReasoningEffort` string to each model descriptor. Use the running session’s `agent.DefaultReasoningEffort` to name a tier only when the model declares it or the adapter actually uses it. Leave the field out otherwise. A missing field alone does not establish provider choice.

Read the current host’s model row and directory’s launch preview together. A refresh can change or withdraw a default. Never infer a default from the order of supported levels. No new request, preference, or change to model selection, external harnesses, or provider requests.

# Explain refused and uncertain starts

The [original plan](https://github.com/prime-radiant-inc/evener/blob/1d7daeaae5dbed72793df8ed22d1cd5c0cbc913a/docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-phase3.md) is historical.
For current behavior and checks, see [ACP launch diagnostics](../../internals/acp-diagnostics.md).

A profile record cannot identify one of two concurrent launches.
Start and Resume can carry the report in their own error data.
A refused resume preserves the thread. A delegated launch can
return a summary without sending stderr to the parent model.

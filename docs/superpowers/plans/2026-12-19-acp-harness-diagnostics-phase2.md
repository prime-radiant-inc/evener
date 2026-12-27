# Inspect the latest failure in Settings

The [original plan](https://github.com/prime-radiant-inc/evener/blob/1d7daeaae5dbed72793df8ed22d1cd5c0cbc913a/docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-phase2.md) is historical.
For current behavior and checks, see [ACP launch diagnostics](../../internals/acp-diagnostics.md).

Settings polls for a small summary. It asks the selected host
for private output only when the operator expands it. Returning
rendered text lets the browser copy the report during a click.
A later launch can replace the record between requests.

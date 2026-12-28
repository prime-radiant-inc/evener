# Capture launch failures

The [original plan](https://github.com/prime-radiant-inc/evener/blob/1d7daeaae5dbed72793df8ed22d1cd5c0cbc913a/docs/superpowers/plans/2026-12-17-acp-harness-diagnostics-phase1.md) is historical.
For current behavior and checks, see [ACP launch diagnostics](../../internals/acp-diagnostics.md).

Doctor needed evidence from the launch itself. A later check
can resolve a different executable or use another account.
The worker captures bounded output and reports it through
`EVENER_ACP_DIAGNOSTIC_FILE`. An older worker can ignore the
variable and still start.

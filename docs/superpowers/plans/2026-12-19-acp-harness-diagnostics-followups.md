# Distinguish a failed write from a lost reply

The [original plan](https://github.com/prime-radiant-inc/evener/blob/1d7daeaae5dbed72793df8ed22d1cd5c0cbc913a/docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-followups.md) is historical.
For current behavior and checks, see [ACP launch diagnostics](../../internals/acp-diagnostics.md).

The watcher can see an answer before the SDK reports a timeout.
It also checks how much of a failed write reached the harness.
A complete JSON request can create a session without a trailing
newline. The hub owns removal of the temporary report.
Doctor reads the saved format without the ACP SDK.

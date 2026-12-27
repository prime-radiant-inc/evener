# Keep a failed harness’s report with its thread

The [original plan](https://github.com/prime-radiant-inc/evener/blob/1d7daeaae5dbed72793df8ed22d1cd5c0cbc913a/docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-phase3b.md) is historical.
For current behavior and checks, see [ACP launch diagnostics](../../internals/acp-diagnostics.md).

The worker saves a separate file so a diagnostic write failure
cannot fault the receipt journal. It asks open clients to read
the thread again. The saved read works after the owner exits.
Thread lists omit the report.

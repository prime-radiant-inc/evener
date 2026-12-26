# Failures seen in the local macOS measurement run

Run: `agent` module, test track with `-short -coverpkg`, `GOMAXPROCS=10`, host load average 35 to 40, commit e07fce9ff7.

## measured-failures-1: a missing `@file` is reported as "escapes working directory" when the working directory is reached through a symlink (confirmed, low, product-defect)

- `TestExpand_AtFileMissing` and `TestExpand_AtFileConfinement/broken_symlink_degrades_to_error_marker` (`agent/command/expand_test.go:222`, `:293`) fail alone with the default macOS `TMPDIR` under `/var/folders`, where `/var` is a symlink. They pass when `TMPDIR` is the physical path.
- Handled in a separate change to `agent/command/expand.go`, outside this roadmap.

## measured-failures-2: three root-module tests fail behind a symlinked temporary directory (confirmed, test fixtures)

- `TestHubRPCThreadStartWithFileDeliversInitialTurnAndServesScratchDoc` and `TestAppThreadLifecycleRestampsScratchDirAfterInitialTurn` in `cmd/evener-hub`, and `TestAutomaticMigrationRecoveryRetainsUnreadableOwnership` in `internal/plugins`.
- They fail with the default macOS `TMPDIR` and pass with its physical path. The scratch-directory test compares a physical path with a symlinked one; the plugins test reports that its injected failure was never reached.

## measured-failures-3: failed in the full run, passed alone (load-sensitive, not root-caused)

- `agent`: `TestCodeModeAgentsE2E_Depth2RecursiveRLM`, `TestCodeModeAgentsE2E_UnawaitedSpawnNoticeAndCrossCellWaitError`, `TestCodeModeAgentsE2E_ParallelSpawnTeardownAndDelegateSendHygiene`, `TestCommunicatePointsToDelegateSendOnlyWhereOffered`, `TestForkPreservesLeadingSpaceInHTMLDraftNames`, `TestCleanHybridCachedToolDescAndZeroInstructionsBloat`, `TestRootBareTextFallbackOneShotPostReplyDrainNotificationParksQuietly`, `TestInlineDelegate_PostHookStopOnSpawnFencesCell`.
- `cmd/evener-hub`: `TestHubRestartCommandRediscoversSuccessor`, `TestRosterConcurrentDrain`.
- `llm`: `TestCoreStreamWireCaptureWithClientTimeoutRetainsFinalSemanticOwnership`.

## measured-failures-4: `TestRoundTimings_Emitted` fails alone too

Already open as issue 9130.

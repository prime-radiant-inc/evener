# x-oracles: what the tests actually check, across Go, TypeScript and Swift

Commit e07fce9ff7. Read-only: no test, build or benchmark was run. The other raw reports cover weak oracles inside their own slices. This one measures the repo-wide patterns and adds what a slice view misses.

## Health

Most oracles are sound. Swift is clean, snapshots are rare, and the internal spies I opened mostly inject faults or count I/O. The weight sits in four Go patterns, mostly in `agent`: tests whose subject exists only in `_test.go`, checks that some wording is absent, refusals matched by prose, and calls whose only check is that nothing panicked.

The error-phrase ratchet this slice was asked to check no longer exists. It was deleted on 2026-11-21.

**Opened:** the retired scanner and its allowlists; `test_only_helpers_test.go`, `wrappers_for_tests_test.go` (most of each); the sandbox snapshot, job-log and environment-policy tests; both fakellm coverage files; about 60 individual sites, each read in its surrounding lines.
**Judged from the matching line only:** the random samples named below.
**Counted, not opened:** everything else. Counts marked "upper bound" include legitimate tests.

## Method

I ported the retired Go scanner (`internal/devtool/copyonly` at `c508fa218c^`) to a scratch Python script and ran it on `git archive` extracts of three commits. It reproduces both recorded allowlist totals exactly (786 and 704), so today's number is comparable. TypeScript and Swift used separate regex scripts, which are rougher.

"Phrase" below means a literal that also occurs in production source and is not shaped like an identifier, a code or a flag.

## Inventory

| Measure | Count | Note |
|---|---:|---|
| Go error-text phrase checks, 2026-10-25, first allowlist | 786 in 247 files | recorded; port agrees (246 files) |
| Same, 2026-11-21, last allowlist before deletion | 704 in 232 files | recorded; port agrees (231 files) |
| Same, now | 739 in 248 files | port |
| Go checks of other output against production Go phrases | 1,295 | upper bound |
| Go checks of phrases from prompt or text assets | 110 | upper bound |
| Go checks that a production phrase is absent | 258 in 130 files | 24 of 30 sampled lines were prose |
| `strings.Contains/HasPrefix/HasSuffix(err.Error(), "literal")` | 1,015 lines | includes machine tokens |
| Go functions named Test with no failure call and no `t` handed on | 60, 531 lines | excludes TestMain and helper processes |
| Go tests or fuzz targets named Nil, NoPanic or similar | 383, 5,049 lines | 213 (1,992 lines) are in coverage-labelled files |
| Go tests whose only non-guard check is `err == nil` | 770 | upper bound, by regex |
| Test or fuzz functions with 8 or more discarded results | 29, 524 discards | |
| Methods declared in `_test.go` on production types | 103, 1,055 lines | `Session` 36, `jobManager` 18 |
| TS strict phrase assertions (literal appears nowhere else in the file) | 173 in 108 files | another 628 also appear elsewhere in the file |
| TS negative assertions on text found nowhere else | 79 | 22 opened, 13 cannot fail |
| TS tests with bare `toThrow()` | 234 | 31 have no other check |
| TS snapshots | 12 matches | 11 are assertions, 1 a comment; one 27 KB `.snap` file |
| Swift equality on a phrase found in production | 25 in 18 files | 20 sampled, all fixture data |

## Findings

### 1. Production code that was dead moved into test files, and its tests still run (high, cross-cutting, about -430)

The last audit's W0-12 set out to delete helpers only tests called. ROADMAP.md:70 records that many were moved into `_test.go` files instead. Some are thin wrappers and useful. Others are complete logic with no production caller, and tests assert on them:

| Test-only code | Tests of it | Production equivalent and survivor |
|---|---|---|
| `sandboxPolicyFromSnapshot`, `cloneSandboxSnapshot` (test_only_helpers:146-190) | sandbox_delegate_covtest:186-271 (6 tests); part of sandbox_delegate_program_fuzz:187-213 | `sandboxPolicyFromStableSnapshot` (delegate_restore_idle.go:396). `TestCovSandboxPolicyFromStableSnapshot` covers nil, bad mode, network and copying |
| `localEnvPolicyFromName` (wrappers:81) | 7 tests in 3 files: subagents_branches:304, 511, 519, 527, 535; subagents_covtest:353; cov_s5_subagents_helpers:55 | none; nothing parses that name |
| `LoadSessionHistoricalJobRecords`, `HistoricalJobRecord` (wrappers:209, 261) | cov_s1_job_log_helpers:50-104 (4 tests); calls in delegate_resource_readonly:261, readonly_unix:103, two fuzz files | none; real readers call `jobstore.ReadEvents` and `Fold` |
| `watchSendArg`, `isEmptyWatchSend` (test_only_helpers:196-219) | session_tools_jobs_covtest2:496, 533; seed100_range_d; contract fuzz | none; `TestJobWatchRejectsRemovedPublicShapes` ("legacy send rejected") shows the tool refuses `send` |

This hides bugs. The sandbox copy returns an ok flag while production returns nil, so the two can drift with every test green. A comment in production (`sandbox_delegate.go:660`) still names the test-only functions as "below".

Related sites already have owners: `readOutputHead`, `outputDropped`, `noteJobActivity`, `abandonRunningJob`, `grepOutput`, `createShell` and `aggregateWatchStatuses` in agent-jobs-watch-transcript-2 findings 2 and 3; the queue entry points in agent-session-client-attention-ask-2 finding 1. They are not in this estimate.

**Plan:** delete the four groups with their tests, drop the calls inside the read-only and fuzz tests, and correct the production comment. Mutations: accept a bad mode, or share the network pointer, in `sandboxPolicyFromStableSnapshot`; the named survivor must fail both.

### 2. Checks that wording is absent pass once the wording changes (high, cross-cutting, about -60)

258 Go checks in 130 files fail only if a production phrase appears. If someone rewords the phrase, the check passes whatever the code does. In a random sample of 30 matching lines, 24 were prose, so expect about 200.

Worst files: `transcript_render_test.go` 19, `apply_patch_test.go` 11, `explain_oneof_test.go` 10, `session_close_warning_test.go` 9, `breaker_dispatch_test.go` 7, `session_tool_repair_issue621_test.go` 7.

Some already match text that no production file contains, so only reverting to the exact old sentence could fail them:

- Go: `local_edit_batch_test.go:408` ("copy it exactly"), `registry_test.go:1351` ("total matches"), `app_host_deploy_test.go:1067` ("releasing the host gate"), `schema_test.go:162` (launchconfig), `system_prompt_test.go:687`, `summarize_fold_test.go:461`, `definitions_test.go:261` ("started job" half).
- Web: `Composer.submit.test.tsx:233, 1355, 1356`; `Composer.controls.test.tsx:289, 1444`; `ModelSwitchTrigger.test.tsx:150`; `TopNotesPanel.test.tsx:257, 552`; `TranscriptDetailEditor.test.tsx:133`; `MobileSettingRows.test.tsx:386`; `Spawn.test.tsx:508`; `Zoom.test.tsx:629`; `ConnectProviderDialog.test.tsx:102`.

Two web tests consist of nothing else: "the timing caption is absent when a turn is busy" (`Composer.controls:1438`) and "the open picker offers no connect-provider entry" (`ModelSwitchTrigger:141`).

**Plan:** in order, (a) delete checks on text that no longer exists, and the two web tests, or replace them with a structural check such as "the picker contains only options"; (b) where the same file has a positive case, assert the literal there too, so a rewording fails loudly; (c) otherwise assert the structured field. `session_tools_file_state_test.go:304` already checks `mm.FileState` before the prose, so its prose line can go.

### 3. 739 refusals are recognised by their prose (medium, cross-cutting, about -300)

| Family | Sites |
|---|---:|
| transcript, jobs and watch argument parsing | 124 |
| worktree tools | 76 |
| delegate store and tree | 64 |
| schema-repair explanations | 51 |
| sshconn and fspaths | 35 |
| transcript package | 21 |
| apply_patch | 20 |
| other | 348 |

277 of the 739 are in 59 coverage-labelled files, so pruning those first removes over a third. Worst files: `session_tools_transcript_branches_test.go` 44, `session_tools_jobs_covtest2_test.go` 28, `apply_patch_test.go` 20, `explain_oneof_test.go` 20, `store_covtest_test.go` 19, `fold_covtest2_test.go` 18, `cov_s4_transcript_fault_test.go` 18.

**Plan by shape, with no production change made only for tests** (testing.md forbids widening production schemas for assertions):

- Argument parsers: one table of rows, each differing from an accepted control in one field. The control proves the row is refused for that field. `TestParseReadSessionTranscriptArgs` (transcript_branches:1361) holds this as unrolled subtests of five to six lines each.
- Worktree tools: extend the sentinels at `session_tools_worktree_unlock.go:15`. That report has the plan.
- `apply_patch`: `PatchMismatchError` already carries `FileState`, `Line`, `Want` and `Got`. Keep one test per advice branch.
- Schema repair writes text for the model. Keep checks on field names and enum tokens, which are data.
- Warnings: 147 of 167 `WarningData` values built in `agent` set no `Code`. Add a code only where a client needs one; elsewhere compare the warning count with a clean run.

### 4. The error-phrase ratchet is gone and the records still say it exists (medium, docs, about +5)

DECISIONS.md Q12 ordered the ratchet and W1-50 depends on it. Commit c508fa218c (#7420), authored by Jesse, removed it 27 days after it landed, with the copy-only and `time.Sleep` ratchets. Under the ratchet the count fell from 786 to 704. In the 33 days since, it rose to 739. Of the net 35, 20 are in one file, `apply_patch_test.go`.

I do not propose rebuilding it. The removal is the later decision, and this audit's rules bar new meta-tests. The evidence does show the count drifts up when nobody watches.

**Plan:** mark Q12, W1-49 and W1-50 as superseded, pointing at #7420, so nobody plans around a tool that is not there. Track the number by rerunning a count at audit time. If Jesse wants enforcement back, that is his call.

### 5. Tests that only show nothing panicked (medium, about -700)

60 Go tests (531 lines) make no check at all. 213 tests with Nil in the name (1,992 lines) sit in 72 coverage-labelled files. Examples: `delegate_delivery_branches_test.go:536, 542`, `delegate_tree_stop_branches_test.go:288, 308, 412, 429`, `relay_session_gaps_test.go:50, 57, 145, 238`, `session_tools_transcript_branches_test.go:2533` (a compile-time interface check written as a test). `delegate_tree_start_branches_test.go:411` checks that two internal constants equal 1 and 2.

**Keep:** race tests that rely on `-race`, such as `session_retirement_release_race_test.go:15`, `script_test.go:119`, `overlay_test.go:793`; no-panic tests of exported API, such as `llm/chan_stream_test.go:52`; and `TestDelegateAttentionResolutionConstants`, whose strings are written to the transcript.

**Plan:** for each guard, look for a production caller that can pass nil. If there is none, delete the guard and its test. If there is one, fold the call into the caller's behavior test or into one table per file. The estimate assumes about a third of the 1,992 lines go; the caller check has not been done.

### 6. Fuzz-tagged coverage programs run code and discard the answers (medium, about -350)

29 functions discard 8 or more results each, 524 in all. Worst: `FuzzFluencyCoverage` 107, `FuzzAuthInstancesFactories` 82, `FuzzLaunchModelsPluginsBoundaries` 38. Helper-based matrices are not in that count: `seed100ToolsRangeD` (`session_tools_jobs_seed100_range_d_test.go`) has 43 discard lines and feeds the dead parsers in finding 1.

**Plan:** the ruling on coverage-wave files applies. The slice reports for tool-fluency, hub-root-rest-1 and agent-cov-fuzz-files own the individual deletions. Finding 1 must land with or after the seed100 files, because they call the same helpers.

### 7. Web and native copy assertions (medium, about -60)

The strict count is 173 in 108 files. Worst: `delegateDetails.test.ts` 10, `hostOps.test.ts` 7, `toolSummaries.test.ts` 6, `VoiceControls.test.tsx` 6. In a sample of 25 literals about 20 read as product copy; the rest were data such as "1.2M tokens" or an SVG viewBox.

`transcriptDisplayStore.test.ts` matches errors by text at 42 `toThrow` sites, using `/unavailable/`, `/changed again/` and similar. Some, such as "connection lost", are errors the test itself scripted and are fine.

**Plan:** where the store throws its own refusals, assert the unchanged draft and the absent request, which most of these tests already do on the next line. The appwire-client and web reports list the sites.

### 8. fakellm's coverage files test the fake (medium, about -330)

`fakellm_coverage_test.go` (176 lines) and `fakellm_covtest_test.go` (174) call private helpers of the fake provider directly: text joining, an ID counter, field accessors. 45 Go files import the fake, and `fakellm_handler_test.go` tests its HTTP behavior. testing.md rules out tests of test-only helpers.

**Plan:** delete both, moving the closed-server and closed-done `Next` cases (coverage:150-176) and the respond-once case (covtest) into the handler file, because a hang there would be hard to diagnose. Mutations: drop array content in `contentText`; stop minting distinct call IDs. An end-to-end test must fail each, or keep that case. Leave `agenttest`, `testwait`, `testperm` and `fakeClient.test.ts`: those cover clock, race and ordering behavior that many tests trust.

### 9. Reflection tests that a removed field stays removed (low, about -45)

`appwire/wiretypes_fuzz_test.go:91` and `internal/launchconfig/types_test.go:11` both check that `RawHTTPLogging` is not a struct field; `spawn_test.go:374` does the same for `LaunchDefaults`; `steeringNotifications.test.ts:94` checks that two function names are not exported. Bringing any of them back is a deliberate edit that review sees.

**Keep** the ones guarding behavior: `launchconfig/schema_test.go:195` (advertised options), `session_origin_test.go:18` (an old environment variable is ignored), `endpoint_config_test.go:191` (retired settings in a user's file), and `publicExports.test.ts:231` (published package surface).

### 10. `not.toThrow(/unavailable/)` accepts any other error (low, 0)

`transcriptDisplayStore.test.ts:1993` and `:2100` are the only two uses. By Chai's documented semantics a negated `throw` with a message passes when a different error is thrown; I did not run it. Line 2100 is backed by the checks after it.

**Plan:** use `.not.toThrow()`. Mutation: make `discardDraft` throw "changed again" at 1993.

### 11. TypeScript tests that match source text (low, about -35)

- `conversation.test.ts:170` compares `appwire/types_turn.go` with exact gofmt column spacing. Adding a longer field name to that Go struct breaks a mobile test.
- `statusFormat.test.ts:137` greps three components to prove a helper is imported.
- `activityHistory.test.tsx:334` slices a method out of React Native's source and runs it. It fails loudly if the method moves, so leave it.
- `hostOps.test.ts:2463` parses Go constants. This is a real cross-language contract; leave it.

**Plan:** delete the spacing test if the generated wire types cover those fields, which needs checking at PR time. Delete the import grep; the behavior is that both gauges show the same tone.

### 12. Refusal tests that accept any error (low, about 0)

770 Go tests check only `err == nil`, and 31 TypeScript tests check only a bare `toThrow()`. Both are upper bounds from a regex, and many are correct, because the input has one possible fault. The risk is a test that fails for the wrong reason, which slice reports found in `transcript_lookup_covtest_test.go`.

**Plan:** no sweep. When a file is converted under finding 3, add the accepted control beside each refusal. Densest: `llm/apilog/record_coverage_test.go` 14 and `codec_coverage_test.go` 13, `delegate_tree_controller_covtest2_test.go` 12, `worktree/predicates_test.go` 12.

## Healthy; leave alone

- **Swift.** 2,780 `@Test` markers and 9,278 `#expect` lines. The 25 phrase equalities I found in 18 files; all 20 sampled are fixture text. 36 tests have no visible check in their body, and the ones listed delegate to waits or helpers such as `rejects`.
- **Snapshots.** Eleven assertions, ten of them small inline request bodies.
- **Spies and mocks.** The two spy-heavy store tests I opened (`threads.outlineCache` 27, `threads.stopCancellation` 19) mostly script storage failures or count disk reads. `DuoSplit.test.tsx` mocks 22 screens to run the real navigator, which is a fair boundary.

## Product defects

None found. The bad-mode sandbox path looked suspicious in the test copy, but production refuses it at `sandbox_delegate.go:494`.

## Recommended sequence

1. Finding 4: correct the records first.
2. Findings 1 and 6 with the coverage-wave pruning, then 5. This removes over a third of finding 3's sites before anyone converts them.
3. Finding 2, dead phrases first, then the paired positives.
4. Finding 3 by family: argument parsers, worktree tools, delegate store, apply_patch.
5. Findings 7 to 12 as small PRs, or folded into slice work on the same files.

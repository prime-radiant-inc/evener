# agent-subpackages-2: memorypages, plugin, provenance, provider, schema, searchresult, skill, task, transcript

Scope: 149 files, 25,333 lines. Method: reading, grep and `git log`. No tests, builds or linters were run, so runtime effects are described and never measured. Net line counts are estimates.

## Reading coverage

- Read in full or nearly so: plugin, provider, skill, provenance, memorypages, searchresult, task, transcript, schema.
- Partly read: `task/store_persistence_fuzz_test.go` (tail helpers), `transcript/one_pass_decode_test.go` (middle), `transcript/resume_decode_work_test.go` (last lines), `schema/code_call_evidence_test.go` (lines 1-94), `schema/display_fuzz_test.go` (after line 75).
- Names only: `schema/schematest` transcript-only helper, `transcript/failures_transcript_only_test.go`.

## Inventory

| package | slice files | test lines | production lines | condition |
|---|---:|---:|---:|---|
| memorypages | 7 | 2122 | 1269 | strong behavior coverage, hand-rolled tree seeding |
| plugin | 22 | 5107 | 1844 | clone walls, plus a 687-line fixed scenario in a fuzz target |
| provenance | 3 | 659 | 303 | good; one weak fuzz target |
| provider | 11 | 2110 | 976 | coverage-wave files repeat behavior tests |
| schema | 43 | 4333 | 3468 | one file per persisted field |
| searchresult | 1 | 49 | 41 | fine |
| skill | 15 | 2519 | 1130 | good; four write helpers, some doubled cases |
| task | 10 | 2399 | 916 | good core tables; duplicated fault matrices |
| transcript | 36 | 7460 | 2776 | excellent race and corpus tests; writer fault tests copied |

Seven slice files carry `//go:build evenerfuzz` and never run in `make test`: `plugin/loader_program_fuzz_test.go`, `provider/profile_program_fuzz_test.go`, `skill/program_fuzz_test.go`, `transcript/failures_fuzz_test.go`, `schema/persistence_fault_program_fuzz_test.go`, `schema/display_fuzz_test.go`, `provenance/fuzz_selfinfluence_test.go`. They run as seed replay in the fuzz lane.

Keep as they are: `resume_corpus_test.go` and `strict_boundary_test.go` tables, turn placement tests, shared-file and shared-create race tests, `ObserveToolParts` parity, task publication serialization, the memory migration race and alternation tests, schema write-lock and observer-append tests, the `SelfInfluenceDepth` table, provider vision and document predicate tables, skill `StrictBooleanValues` and directory-link tests, searchresult. Legacy and persisted-state tests stay.

No product defect was found.

## Findings

Every deletion below needs a seeded mutation at PR time showing that the named survivor fails. Use `scripts/ops/test-inventory.sh` and `go run ./cmd/evener-dev/bin dev test-redundancy`.

### agent-subpackages-2-1. Fixed scenario matrices are packaged as fuzz targets (high, over-testing, cross-cutting)

- `plugin/loader_program_fuzz_test.go` (687 lines, tagged). `assertPluginLoaderProgramErrorPaths` (:444) and `assertPluginLoaderProgramInjectedFailures` (:557) take only the fixture, so fuzz bytes cannot vary them. The scenario repeats `plugin_test.go:241,283,326,342,665,867`, `agents_test.go` and `discover_test.go`.
- `task/store_fault_program_fuzz_test.go` (331 lines, untagged, so it runs in `make test`). `taskFaultLifecycleMatrix` (:79-237) is a fixed sequence that repeats `task_store_test.go`; the faults at :239 and :253 repeat `task_store_publication_regression_test.go:14`.
- `provider/profile_program_fuzz_test.go:198` `assertProviderPurePrograms` is fixed. `provider/profile_overrides_fuzz_test.go:116` `assertOverrideFaultBranches` is also fixed and runs per input; its bad-shape loop is `_, _, _ = replaceCommunicateOutputSchema(...)` and `_, _ = addDecisionToSchema(...)`, which asserts only "no panic".
- `schema/persistence_fault_program_fuzz_test.go` (124 lines, tagged). The one `uint8` input picks one of two ids and a nanosecond.
- `skill/program_fuzz_test.go` (239 lines, tagged). Body and raw text vary; the discovery layout and shadowing expectations are fixed.

Some of these hold the only proof of a behavior, and three packages hold it outside the default lane:

| behavior | only home today | default-lane home |
|---|---|---|
| `pluginAbs`, `pluginStat`, `pluginReadDir` faults propagate | loader_program :568-590 | plugin table |
| a discovery fault yields a zero `Instance` | loader_program :609-627 | plugin table |
| write, rename, mkdir, marshal, read-dir fault of session metadata, temp file removed after a failed rename | schema persistence_fault_program | schema table |
| task `.tmp` cleanup after a rename fault, Load faults, direct `hasCycle`, year-10000 marshal failure | store_fault_program | task table |

Plan, one PR per package: move those rows into ordinary tables, move `taskFaultPlan` (:305) into a task helpers file because `task_store_publication_regression_test.go:22,51,76,198` uses it, then delete the programs. Registry rows in `scripts/fuzz/fuzz-targets.txt`: 117 (`FuzzPluginLoaderProgram`), 132 (`FuzzTaskStoreFaultProgram`), 138 (`FuzzProviderProfilesProgram`), 140 (`FuzzSkillDiscoveryProgram`), 341 (`FuzzSchemaPersistenceFaultProgram`). Real fuzz targets stay: `FuzzPluginLoad`, `FuzzPluginManifestParse`, `FuzzParseAgent`, `FuzzParsePluginHooks`, `FuzzApSkillFileParse`, `FuzzSessionMetaRoundTrip`, `FuzzTaskStoreLoad`, `FuzzTaskStore`, `FuzzParsePage`, `FuzzProvenance`, `FuzzProfileOverrides`. Before deleting the skill program, diff its shadowing expectations against `skill/discovery_test.go:43`.

Estimated net: -1,250.

### agent-subpackages-2-2. FuzzTaskStore steers around a bug that was fixed (high, weak-oracle)

`task/store_crud_fuzz_test.go`: a "KNOWN BUG" comment in `taskUpdates` (:167 on) says Update is not atomic, and `depSafe` therefore removes `TaskInProgress` from every dependency-bearing update. The NOTE near :83 says Update can half-apply in memory. `task/task_update_atomic_test.go:5-10` says "Update now validates the projected dependency graph up front, so a rejected batch leaves the store exactly as it was." `git log` shows commit 259bc691e8 as both the atomic fix and the fuzzer's registration.

The fuzzer cannot generate the input that found the original bug, and it checks only disk bytes after a rejection.

Plan: delete `depSafe` and both comments, use `statuses` for every update, compare `s.View()` before and after a rejected Append or Update. Proof mutation: apply statuses before dependency validation in Update; seed replay must fail. Include one seed that rejects a batch with in_progress plus a bad dependency. Net about 0.

### agent-subpackages-2-3. No test proves a rolled-back write leaves the failure count alone (medium, coverage-gap)

`transcript/writer_failures_test.go:114` `TestWriterDoesNotCountAnEntryThatFailedToLand` says "an append that errored (and rolled back)" is not counted, then only appends to a closed writer. All `FailedToolCalls` assertions are at `cov_s4_transcript_fault_test.go:450,519`, `writer_failures_test.go:35-129` and `writer_boundaries_test.go:254,334`; the fault-injected ones all expect a count for lines that did land. An implementation that observes the turn before the write is settled would pass.

Plan: turn it into a two-row table, closed writer and injected write fault with a clean rollback, using `faultPlan(5)` and `DoorDurable` as `recorded_hook_test.go:98-116` does for its hook. Proof mutation: call `failures.Observe` before the write. Net +15.

### agent-subpackages-2-4. Transcript writer fault tests are one setup copied many times (medium, duplicate-tests)

Tables to form:

| table | members |
|---|---|
| durable append faults (fault index, wants) | cov_s4 :163, :193, :216, :266, :330 |
| buffered and durable door twins | writer_boundaries :203/:284, :241/:321, and :348 with cov_s4 :295 |
| reopen faults | cov_s4 :739, :757, :841, :861 |
| sync interval | transcript_test :149, :201, :239, :282 (about 12 shared setup lines each) |

Tests to fold:

| fold | survivor | retain in survivor |
|---|---|---|
| cov_s4 :120 `TestAppendDurable_Success` | transcript_test :201 | entry read-back |
| cov_s4 :239 `TestAppend_SyncFailsNoRollback` | cov_s4 :483 | `Poisoned()` is false |
| cov_s4 :80 `TestAppend_HappyReadBack` | record_test :24 | turn text read-back |
| cov_s4 :562 `TestClose_FlushesAndIdempotent` | transcript_test :149 | second Close returns nil |
| durability_test :130 | durability_test :226 (same faults 6, 7, 9) | `errors.Is(fault.ErrInjected)`, `Poisoned()` is false |

Nil and closed writer behavior is stated in cov_s4 :527, durability_test :257 and :282, and record_test :79. Use one door-by-receiver table at record_test :79 with the nil `DoorSynced` row and the file-unchanged check. Keep `TestWriterAppendRechecksClosedStateAfterLock` (writer_boundaries :88): it is the only one that proves the check happens under the lock.

Estimated net: -430.

### agent-subpackages-2-5. Transcript read-back helpers exist six times and shared helpers sit in topical files (medium, duplicate-helpers)

Readers: `readTranscriptLines` (transcript_test :21), `faultTestEntries` (cov_s4 :457), `decodeMemEntries` (durability_test :154), `scanMemEntries` (deferred_door :44), `readSharedFileEntries` (shared_file :324), `splitTranscriptLines` (format_v2 :253). `decodeMemEntries` skips lines it cannot decode, so a corrupt line shows up only if the caller also checks a count. Inline splits: cov_s4 :101, :463, :721; shared_file :64, :330; writer_boundaries :72, :267, :364, :415; machinery_flag :46, :74.

Shared helpers used across files but living in topical ones: `faultTestHeader` and `faultPlan` (cov_s4 :21, :34), `steeringTurn` and `newSharedFileTranscript` (shared_file :26, :42), `toolResultTurn` (failures_test :18), `newRecordWriter` (record_test :13), `corpusLine` (resume_corpus :60), the partial-write filesystem (writer_boundaries :138).

`faultPlan` exists, yet `bytes.Repeat([]byte{0x01}, 128)` is respelled at cov_s4 :267, :296, :350, :406, :484 and writer_boundaries :395. The same plan is built in `task` (`taskFaultPlan`), `agent/execenv/cov_s4_local_test.go:563,611` and `agent/internal/jobstore/cov_s4_jobstore_test.go:276`.

Plan: add `transcript_helpers_test.go` with one strict reader, `readEntries(t, fs, path)`, and move the shared helpers there. Make `faultPlan` variadic over op indices. If the execenv and jobstore owners agree, put it in `fuzz/fault` beside `FromBytes`. Net -170.

### agent-subpackages-2-6. Resume and decode tests repeat rows of the corpus tables (medium, duplicate-tests)

| test | already covered by |
|---|---|
| decode_validated_test :39 `TestDecodeEntry_MultipleJSONValues` | strict_boundary_test :29, trailing value row |
| format_v2_test :235 `TestResumeWriter_MissingHeader` | resume_corpus :188 `no_header`, format_v2 :51 |
| format_v2_test :190 `TestResumeWriter_BlankLines` | resume_corpus :169 `blank_lines` |
| format_v2_test :86, cov_s4 :776 | resume_corpus :104 `partial_tail_after_crash` |
| header_only_reopen_test :13 | resume_corpus :210 `header_only`, after adding the non-nil entries check |
| format_v2_test :51, v1, non-entry and empty rows | resume_corpus :216, :222, :199 |

Keep the missing-version and duplicate-header rows of format_v2 :51, moved into the corpus. cov_s4 :805 and :825 fit the corpus as rows. Before each deletion check that the corpus runner asserts the same thing, notably that the file is unchanged after a refusal. Net -170.

### agent-subpackages-2-7. Agent, command and hook parser tests are clone walls (medium, duplicate-tests)

- `plugin/agents_test.go` (682 lines): 29 `TestParseAgent_*` functions of the form parse, check err, check one field. `ToolsList` (:209), `TasksList` (:464), `ModelOverride` (:528), `ColorOverride` (:545) and `SystemPromptFromBody` (:562) are subsets of `ValidFull` (:10) and `Minimal` (:79).
- `plugin/commands_test.go`: 7 `TestParseCommand_*` (:91-:239), 9 `TestDiscoverPluginCommands_*`, 4 `TestResolveCommand_*` (:411-:440).
- `plugin/hooks_test.go`: `FieldsNowCaptured` (:267) is a subset of `CapturesArgsShellAndMetadata` (:286); `ExpandsPluginRoot` (:87) pairs with `ExpandsPluginRootInArgs` (:407); the two SchemaMeta tests (:434, :461) differ by wrapper only.
- `TestDiscoverPluginAgents_BadAgentFile` (agents :667) and `TestDiscoverPluginCommands_BadCommandFile` (commands :342) repeat `TestLoad_SkipsAMalformedComponentFileAndKeepsTheRest` (plugin_test :867).
- `writeAgentFile` (discover_test :115) already writes component files; eight command tests hand-roll the same mkdir and write.

Plan: one accepted table with a whole-struct `DeepEqual` and one rejected table per parser. Whole-struct comparison is stronger than today's one-field checks. Rename `writeAgentFile` to `writeComponentFile`. Net -620.

### agent-subpackages-2-8. plugin_test.go and evenerwide tests repeat setup (medium, duplicate-tests)

- `TestResolveComponentDirs_*` (:375, :393, :414, :440, :523), `TestDiscoverPluginMCPConfigs_*` (:540, :564, :586, :608, :628, :639, :665) and `TestLoadPlugin_MCPConfigWarn_*` (:730, :815, :841) are three tables.
- `TestParsePluginManifest_InvalidNames` (:138) repeats `TestValidatePluginName` (:16); one bad name proves the wiring.
- `TestLoadPlugin_WithMCPConfigs` (:685) and `WithInlineMCPServers` (:705) are covered by `TestPluginLoader_HubLaunchEnvDoesNotExposeAmbient` (:940). Confirm by mutation.
- Several fixtures ignore `os.MkdirAll` and `os.WriteFile` errors (:399-422, :468-505, :543 on), so a broken fixture looks like a discovery result.
- `evenerwide_test.go` sets `XDG_CONFIG_HOME` 12 times. `IsolatedXDGConfigHome` (:116) mostly proves `t.Setenv`. `Advisories` (:216) overlaps `UnenforcedFrontmatterIsCompatibilityAdvisory` (:201).
- `plugin_read_fifo_unix_test.go:51-175` holds eight tests of one shape: a table of path and probe.

Net -400.

### agent-subpackages-2-9. SessionMeta and Turn round trips use one file per field (medium, duplicate-tests)

Members: `cov_s5_snapshot_test.go:20`, `snapshot_last_message_test.go:12`, `snapshot_turn_ended_test.go:13`, `snapshot_worktree_test.go:15,61`, `session_meta_mcp_children_test.go:14`, `session_meta_mcp_marker_test.go:12`, `snapshot_shared_notes_test.go:5,22`. For Turn: `communicate_state_test.go:48,118` and `turn_provenance_test.go:9`, which have the shape of `TestNewTurnFieldsRoundTripAndStayInKeyOrder` (turn_identity :19).

Plan: one `session_meta_roundtrip_test.go` table of (wire key, set, want JSON, omitted when zero) through both JSON and the file round trip; add the Turn fields to turn_identity :19. Keep wire keys as literals, because persisted key names are the contract. Legacy-key tests (`snapshot_retired_key`, `ask_user`, CleanBreak at cov_s5_snapshot :101, `skill_lifecycle`) stay. Net -220.

### agent-subpackages-2-10. Schema metadata listing and validation tests need op tables (low, duplicate-tests)

- `snapshot_meta_errors_test.go:19,67,106` build three trees for what `snapshot_meta_files_test.go:18` builds in one.
- `snapshot_id_validation_test.go:76,91,106` loop the same ids over Save, Append and Load.
- `snapshot_meta_symlink_unix_test.go:64,105` and `snapshot_meta_wrapper_test.go:24,61` are pairs that differ by filesystem.
- `sessionmeta_revision_test.go:17` is contained in :38 except for the tombstone file-exists check.

Keep `TestSaveSessionMetaRefusesToEscapeSessionsDir` (:121). Net -170.

### agent-subpackages-2-11. Task store rejection and copy tests are repeated (medium, duplicate-tests)

- `cov_s5_task_test.go:11,20` (save error surfaces) is covered by `task_store_publication_regression_test.go:14`, faults 0-3. `cov_s5_task_test.go:35` is covered by `assertReloadedTasks` there. The file goes away.
- The populate, append, update and ApplyBatch rejection blocks in publication_regression :14-96 and :183-212 are one table over operations. The fenced-store pair (:133, :214) shares it: ApplyBatch becomes a fourth row at :133.
- `task_store_test.go:730,756,788,815` are four deep-copy tests, one per accessor; `TestView_ReturnsCopy` (:685) is a subset of :730.

Proof mutations: publish before save; return the internal slice from each accessor. Net -220.

### agent-subpackages-2-12. Provider coverage-wave files repeat the behavior tests (medium, duplicate-tests)

| coverage-wave test | survivor | unique part to move |
|---|---|---|
| cov_w2tail_profile :88 `WithModel_Paths` | profile_test :195 | Codex off-allowlist id kept verbatim |
| cov_w2tail_profile :35 `ConfiguredCheapModel_Nil` | profile_overrides_test :291 | nil `ConfiguredCheapModel` |
| cov_w2tail_profile :20 | profile_overrides_test :332 | default fallthrough |
| cov_w2tail_overrides :12, :40, :75 | profile_overrides_test :153, :16 | `applied` flag, "no output" and "output is not a map" rows |
| provider_covtest :8 | profile_overrides_test :291, profile_test :133 | returned effort slice is a copy |
| profile_maxoutput_test :9, first half | profile_test :133 | second half |
| profile_overrides_test :273 `TestCrossProviderRef` | profile_test :195 | distinct rows only |

`reasoningFixture` (profile_reasoning_resolution :169) repeats `fixtureRegistryWith` (profile_test :28), which already takes extra providers. `TestCheapContextWindowSize` skips at profile_overrides_test :469 when "the embedded registry names no window for openai/gpt-5-mini", so losing that data turns the test off silently: use the fixture registry. Net -230.

### agent-subpackages-2-13. Error copy is used as an oracle (medium, weak-oracle)

`docs/developing-evener/testing.md` forbids matching error text. Sites:

- A sentinel exists already: task_store_publication_regression :133 and :214 match "unavailable" while `ErrTaskStoreUnavailable` is at `task/task_store.go:23`.
- `transcript/read_header_test.go:55` matches "missing transcript header". `ReadHeader` returns `ErrUnsupportedFormat` with that text; `ErrMissingHeader` is wrapped only by Scan. Assert `ErrUnsupportedFormat`, or have `ReadHeader` wrap the sentinel too.
- `transcript/cov_s4_transcript_fault_test.go:176,206,282,386,389` match "rollback failed" and similar; `Poisoned()`, `errors.Is(fault.ErrInjected)` and the file bytes state the same facts. `format_v2_test.go:272,285` should use `fs.ErrNotExist` and unchanged-target checks.
- `task/task_store_test.go:473,491` compare whole sentences. Their real claim is which task ids are blamed, so expose or check the ids.
- `plugin/agents_test.go:137,152,168,184,520,523`, `plugin/plugin_test.go:133`, `plugin/json_depth_regression_test.go:30` (encoding/json's own text), `provider/resolve_test.go:15,18,40`, `schema/snapshot_meta_symlink_unix_test.go:50,93,132`.

Exempt: `schema/launch_prompt_test.go` matches persisted legacy prose, and memory index lines are a generated data format.

Where the refusal has no typed cause, pair each bad input with its nearest accepted input. Net -10.

### agent-subpackages-2-14. Differential persistence fuzzers are cloned three times (medium, over-testing)

`transcript/persistence_fuzz_test.go:47`, `task/store_persistence_fuzz_test.go:46`, `schema/snapshot_persistence_fuzz_test.go:47` each redeclare an op reader, an error-parity check and tree or bytes parity helpers. Each runs the same operations on afero's OS and memory filesystems and compares them. The schema header calls it "the behavior guard for the seam refactor", which is finished.

Plan: check that each invariant (reload equals live state, no stray temp files, rejected operation leaves bytes alone) lives in `FuzzTaskStore`, `FuzzTranscriptWriterRoundTrip` and `FuzzSessionMetaRoundTrip`; add what is missing, then delete the three files with registry rows 339, 340 and 348. Risk: real-disk behavior is also covered by the shared-file and flock tests, but confirm rename-over-existing on disk stays exercised in each package. Net -550.

### agent-subpackages-2-15. File names, test names and comments carry coverage and review history (medium, organization)

Files: `transcript/cov_s4_transcript_fault_test.go` (878 lines of real behavior), `task/cov_s5_task_test.go`, `plugin/cov_s5_eventtier_test.go`, `plugin/evenerwide_covtest_test.go`, `schema/cov_s5_snapshot_test.go`, `schema/schema_covtest_test.go`, `skill/cov_s5_skills_test.go`, `skill/fuzz_ap_skills_test.go`, `provider/cov_w2tail_profile_test.go`, `provider/cov_w2tail_overrides_test.go`, `provider/provider_covtest_test.go`.

Names: `TestCov_*`, `TestCov*`, `TestW2Tail_*`, `FuzzWvSelfInfluenceDepth`, `FuzzApSkillFileParse`.

Comments: a grep for round numbers, FU3, severity tags, gremlins, "Fix N", "Phase N" and section signs gives 34 lines in 14 files. `evenerwide_covtest_test.go:12,26,42` cites source line ranges.

Plan: do this after findings 4, 6, 9, 11 and 12, which remove most of the content. Split what remains of cov_s4 into `writer_faults_test.go` and `reopen_faults_test.go`. Keep each comment's invariant and drop its history. Renaming fuzz targets changes registry rows 139 and 438 and their corpus directories. Net -60.

### agent-subpackages-2-16. Cross-process lock tests prove blocking by waiting 150 ms (medium, flaky-risk)

`schema/snapshot_revision_flock_unix_test.go:43,88` treat silence for 150 ms as proof that the writer is blocked on the flock. A goroutine that has not been scheduled is also silent, so on a loaded host the test passes without having reached the lock. The second test also depends on the append having reached the lock before the file changes.

Plan: signal arrival at the lock before asserting. `snapshot_observed_by_test.go:105-189` already does this for the in-process lock with `blockingRenameFS`. The seam must sit at the flock attempt; if production has none, hold the flock, check the file is unchanged after a non-blocking lock probe, then release and check the result. Net 0.

### agent-subpackages-2-17. FIFO tripwires are copied, and one test has none (low, duplicate-helpers, cross-cutting)

`withinFIFODeadline` and `mkfifoAt` are near-identical in `agent/plugin/plugin_read_fifo_unix_test.go:24,39` and `internal/plugins/openblock_fifo_unix_test.go:24,39`. Hand-rolled versions: `skill/read_capped_unix_test.go:42`, `memorypages/memory_migrate_unix_test.go:93,119`. `memorypages/memory_page_unix_test.go:14` `TestListMemoryPagesSkipsFIFO` calls directly, so a regression hangs the whole test binary until the go test timeout.

Plan: put the pair in `agent/internal/agenttest`, use it from plugin, skill and memorypages (four callers). The root-module copy stays unless a shared package appears. Net -45.

### agent-subpackages-2-18. memorypages keeps test-only wrappers and hand-rolled tree setup (low, dead-code)

`memorypages/wrappers_test.go` (68 lines) holds five functions that only drop the context from `*Ctx` production functions, with production contracts in their doc comments. Those comments can drift unseen. Call the production functions with `t.Context()` and move any missing contract text to them.

A `writeScope(t, scope, map[string]string)` replaces write loops in memory_migrate_test (:102, :182, :209, :230, :254, :355, :381, :407, :429, :484), alternation (:150, :224, :264) and unix (:28). Every migration test stays. Net -110.

### agent-subpackages-2-19. Permission tests skip on uid 0 rather than probing enforcement (low, other, cross-cutting)

`plugin/evenerwide_covtest_test.go:46,76`, `memorypages/memory_migrate_unix_test.go:20`, `memorypages/memory_migrate_alternation_unix_test.go:259`. testing.md asks for `testperm.RequireUnreadablePathEnforced`. That package is `cmd/evener-hub/internal/testperm` in the root module, so agent code cannot import it. The same `Geteuid() == 0` check appears 42 times across `agent` and `internal`.

Plan: one owner moves testperm somewhere both modules may import, then every site adopts it. For plugin alone, the `pluginReadFile` seam used at `plugin_test.go:910` avoids chmod. Net -5.

### agent-subpackages-2-20. Skill tests have four write helpers and doubled cases (low, duplicate-tests)

- Helpers: `writeSkill` (cov_s5_skills :11), `portableWriteSkill` (discovery :18), `writeLoadFixture` (load :423), and inline writes in availability_test. `decodeSkillDocument` (load :433) exists, but load :16 and description :169 decode inline.
- `TestSkillLoadReadsBundledSourceFromEmbed` (load :101) repeats `TestBundledSkillLoadsFromEmbed` (discovery :125). `TestSkillLoadKeepsFilesystemOverrideNonBundled` (load :172) is a subset of discovery :155. `TestParseRecoveryRejectsDuplicateResolvedAliasKey` (frontmatter_strict :31) repeats a row of description :106.
- load :288, :317, :341 share parse, write, load and digest: one table.
- `TestBundledDiscoveryAndLoadCreateNoTempDirs` (discovery :203) scans the shared temp directory, so another process creating an `evener-skills-` entry fails it. Point `TMPDIR` at `t.TempDir()`.

Net -170.

### agent-subpackages-2-21. Provenance and failure-counter fuzzers miss the states they are named for (medium, coverage-gap)

- `provenance/provenance_fuzz_test.go:31` builds causal values without `FireKeys` and never checks the per-watch bound. Only unit tests (:59, :91) cover it.
- `provenance/fuzz_selfinfluence_test.go:19` uses a fixed two-entry chain and bounds-only oracles; the table at provenance_test :234 is stronger.
- `transcript/failures_fuzz_test.go:82` `FuzzFailureCounterAttribution` derives call ids from position (`'a'+i%26`), so a result meets its call only 26 turns later, and never marks a nameless result as an error, so resolving a name from an earlier call never changes the count.

Plan: generate `FireKeys` in `FuzzProvenance`, assert the bound and the depth invariants, delete the self-influence file and registry row 438. In the counter fuzzer, draw ids from a small pool and let nameless results carry errors. Proof mutations: remove the FireKeys bound; make nameless results resolve to an empty name. Net -30.

### agent-subpackages-2-22. A stale comment, and batch appends that production never makes (low, docs)

`transcript/durability_test.go:15-17` says the batch primitive "has no production caller until then". `appendBatch` is called from `record.go:99,112`, always with exactly one turn. Multi-turn batches appear only in tests: durability_test :18 and :64, transcript_append_bytes_test :138.

Plan: fix the comment. Whether to narrow the primitive to one turn and drop the multi-turn tests is a production design question for Jesse; it is outside this audit's test-only changes. Net -3.

## Recommended sequence

1. Correctness of the oracles: findings 2, 3, 21, 16. Small, no deletions to argue about.
2. Shared helpers: finding 5, then 17 and 18. Later folds use them.
3. Task: finding 11 with the task part of 1.
4. Transcript: findings 4 and 6, then the transcript part of 13.
5. Plugin: findings 7 and 8 with the plugin part of 1.
6. Provider and schema: findings 12, 9, 10 with their parts of 1.
7. Finding 14, after the invariant fuzzers are confirmed to hold each check.
8. Skill: finding 20. Then finding 15 renames what is left.
9. Findings 19 and 22 when their cross-slice or production decisions are made.

Estimated total: about -4,850 lines, roughly 19 percent of the slice. Findings 1, 7, 14 and 4 give most of it.

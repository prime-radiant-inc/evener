# PastIndex Slim Rows Phase 1a Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the hub's retained `schema.SessionMeta` per past session with a slim resident row, and load the full meta from `meta.json` only for detail reads. Target: the `PastIndex` heap share drops from ~278 MB to ~25 MB at today's 19.5k sessions.

**Architecture:** `hubcore.PastIndex` (cmd/evener-hub/internal/hubcore/past.go:35-154) keeps every past session's full `SessionMeta` in `all []PastEntry` and `byID map[string]PastEntry` for the process lifetime; the two copies share string bytes but duplicate the struct. A new `PastRow` holds the fields every non-detail reader needs — ordering, title, lineage, project, model recents, row facts — plus `StateDir` to locate the session. Full metas are rebuilt on demand with `schema.LoadSessionMeta(stateDir, id)`, the same file `Rebuild`'s `scanAll` already reads (past.go:375-395). The SQLite FTS mirror keeps its existing columns and stays the durable text index.

**Tech Stack:** Go stdlib, `agent/schema` (`SessionMeta`, `LoadSessionMeta`), the existing SQLite FTS mirror in `index.db`. No new dependencies.

**Product contract:** S10 History and transcript owns this data and states the rule this plan follows: "Transcript records are authoritative; indexes, client projections and the browser's outline-backed session-history cache ... are derived storage" (docs/product/subsystems.md:374). S02 Browser workspace owns the navigation surface that reads the index (docs/product/subsystems.md:262). The index stays derived and rebuildable; no phase moves authority into it, and no phase changes what a recovery path can read from `meta.json` or the transcript.

## Measured baseline (2026-12-08)

- `~/.local/state/evener/projects/*/sessions/*.meta.json`: **19,467 files**, **255.2 MB**, average **13,744 B** per file.
- Average string bytes retained per decoded meta: **11,881 B**. The 2026-12-07 live hub profile measured 278 MB in `PastIndex` (77% of a 360 MB heap). At today's 19,467 rows that is 14.3 KB/row, consistent with the file measurement plus struct and map overhead.
- Average length of the resident candidates: id 22 B, name 29 B, `original_prompt` 3,023 B, parent 21 B, working dir 155 B, branch 19 B, model 16 B, `last_message` 153 B, profile 10 B. 2,723 sessions (14%) have no `name` and need `original_prompt` for their title.
- Largest on-demand-only fields: `config` 1,807 B, `launch_env_baseline` 647 B, `skills` 432 B, `env_context` 304 B.

Sizes in this plan use those measurements plus Go value sizes (string header 16 B, slice/map/pointer 8 B, `time.Time` 24 B). The index stores each row in both the slice and the map, so string bytes are counted once and headers/struct fields twice.

## Consumer inventory

Every production reader of `PastIndex`, its accessors, and the `SessionMeta` paths it exposes. `R` = must be served from the resident row; `D` = may load the full meta.

| File | Access | `SessionMeta` paths read | Class |
|---|---|---|---|
| `internal/hubcore/past.go` | Definition; `Rebuild`/`scanAll`/`UpdateMeta`/`foldOne`/`probeOne`/`evict`/`publishFTS`/`rootFingerprint` calls | all fields while building; resident fields in `matches` (`Name`, `OriginalPrompt`, `ID`, `EnvInfo.WorkingDir`), `metaNewer` (`Revision`, `UpdatedAt`, `NameUpdatedAt`), `ftsRowEqual` (`Name`, `OriginalPrompt`, `EnvInfo.WorkingDir`) | R + build |
| `internal/hubcore/past_root_fingerprint.go` | `rootFingerprint` | the 22 `shownMetaFields` (ID, Name, OriginalPrompt, ForkLabel, ParentSessionID, IsSubagent, Origin, Model, Manager, CreatedAt, UpdatedAt, LastTurnEndedAt, LastMessage, TurnCount, AcceptedInputTurns, ObservedBy, WorktreePath, WorktreeManaged, WorktreeRestoreRoot, EnvInfo.WorkingDir, EnvInfo.GitBranch, JobTreeRootSessionID) | R |
| `internal/hubcore/session_order.go` | `sessionMetaLess`, `sessionMetaOrderKey`, `liveEntryOrderKey` (calls `Find`) | ID, CreatedAt, UpdatedAt, Name, OriginalPrompt, ForkLabel, IsSubagent | R |
| `internal/hubcore/root_index.go`, `internal/hubcore/tree.go:630-648`, `internal/hubcore/tree_live.go:229-302` | `NewRootIndex`, `nestedSessionIDs`, live/tree row facts | ID, IsSubagent, ParentSessionID, ForkLabel, LastMessage, Manager, LastTurnEndedAt, TurnCount, AcceptedInputTurns | R |
| `internal/hubcore/config.go:67` | `WebConfig.Past` field | none | wiring |
| `web_api_tree.go:368-461,1195-1196` | `All`, `RootIndex`, `Lookup` | ParentSessionID, JobTreeRootSessionID, ID, ACPHarness; all shown fields through `BuildTree`/`EffectiveWorkingDir` | R |
| `navigation_service.go:1723-1736` | `FindIndexed`, `AllMetas` | IsSubagent, ParentSessionID, ForkLabel, ID | R |
| `app_search.go:83-414,440` | `MatchIDs`, `RootIndex`, `SearchAdmitted`, `Find`, `Lookup`, `All` | ID, Name, OriginalPrompt, EnvInfo.WorkingDir, CreatedAt, UpdatedAt, IsSubagent, ParentSessionID | R (prompt substring moves to FTS in 1c) |
| `app_threadlist.go:237,458` | `Search`, `Find` → `pastEntryThreadForList` | ID, Name, OriginalPrompt, EnvInfo.WorkingDir, ParentSessionID, IsSubagent, CreatedAt/UpdatedAt, ACPHarness, ProfileID, Model | R + D |
| `app_threadread.go` | `Find` via `pastEntryForRead`; full thread projection | all fields: ProfileID, Model, Config (ReasoningEffort, Sandbox, SandboxNet, SkillsDirs, PluginDirs), DivergenceTurn, Goal, HumanNote, AgentNote, SessionURLs, CumulativeUsage, WorkMillis, VisionModel, EnvInfo (WorkingDir, GitBranch, GitOriginURL), Description, AllowedTools, JobTreeRootSessionID, ScratchTempDir | D |
| `app_restart_required.go:119-179` | `Find`/`pastEntryForRead` walk | IsSubagent, JobTreeRootSessionID, ParentSessionID, ID; full meta for the persisted descriptor | R + D |
| `app_transcripts.go:82-104` | `Rebuild`, `All`, `TurnCount`, `pastEntryThread` | TurnCount; all fields through the thread projection | R + D |
| `app_session_activity.go:19-51` | `PastEntry` parameter | ID, StateDir | R |
| `session_reads.go:580-626` | `PastEntry` parameter | ID, StateDir | R |
| `session_controls.go:178-184` | `PastEntry` parameter | ID, StateDir | R |
| `session_tools.go:857` | `pastEntryForRead` | ID, StateDir | R |
| `app_sources.go:284,576` | `pastEntryForRead` readiness; ownership ancestry walk | ID, IsSubagent, JobTreeRootSessionID, ParentSessionID, StateDir | R |
| `acp_archive.go:11-81` | `Find`/`pastEntryForRead` | ACPHarness, EnvInfo.WorkingDir, full meta to `acpbridge.ProfileForSession`, StateDir | R + D |
| `app_daemons.go:243-245` | `Find` | Name | R |
| `app_threadlifecycle.go:329-1945` | `Find`, `Rebuild` | ProfileID, Model | R |
| `app_rename.go:59-130` | `Find`, `UpdateMeta` | full meta loaded by `loadSessionMetaForRename`; `Find` result only names the ID and StateDir | D |
| `app_models.go:59` | `RecentModels` | ProfileID, Model, IsSubagent | R |
| `app_rpc.go:1248-1263,2274` | `pastEntryForRead`, `RecentProjectDirs` | ID; EnvInfo.WorkingDir, IsSubagent, WorktreeManaged, WorktreeRestoreRoot | R |
| `app_rpc_settings_overview.go:53` | `len(AllMetas())` | none (count only) | R |
| `app_jobs.go:64-107` | `pastEntryForRead` | ID, StateDir | R |
| `app_tasks.go:83-87` | `pastEntryForRead` | ID, StateDir | R |
| `app_mutation_status.go:49-56` | `savedEntryForRead` | ID, StateDir, full meta to `acpbridge.ReadMutationStatus` | D |
| `app_session_delete.go:40-47` | `Find` | StateDir | R |
| `project_delete.go:195-678` | `All`, `ConfirmAbsent`, `StateGlob`, `FindIndexed` | EffectiveWorkingDir (`WorkingDir`/`Worktree*`), IsSubagent, ParentSessionID, JobTreeRootSessionID, ScratchTempDir, StateDir, ID | R + D |
| `scratch_reconcile.go:54-57` | `All` | ScratchTempDir | D |
| `scratch_serve.go:33-35` | `FindIndexed` | ScratchTempDir, ScratchTreeRootID, ScratchDirSessionID, JobTreeRootSessionID, IsSubagent, ID | D |
| `doc_serve.go:299-306,665-673` | `Find`, then `LoadSessionMeta` | StateDir, then the full meta | R + D |
| `image_serve.go:52-61,248-251` | `Find` | ID, StateDir | R |
| `history_serving.go:35-50` | `PastEntry` parameter | StateDir, ID | R |
| `main_background.go:44-45,185-205` | `RefreshOne`, `All` | ID, StateDir | R |
| `past_sweep.go:47-88` | `Rebuild`, `StateGlob` | none directly (message search consumes ID/StateDir via `All`) | wiring |
| `hub_startup.go:178-410,1034` | construction, sweep, config | none | wiring |
| `main.go:725-726` | `SetOnRootChange` | none | wiring |
| `web_api.go:109-112` | `StateGlob` | none | wiring |
| `internal/hubcore/roster.go:392` | comment only | none | wiring |

Test-only: `internal/hubtest/ids.go` constructs `PastEntry` fixtures. Non-Go clients (`appwire-client/typescript/types.gen.ts:5146`, `ios/.../WireTypesS.swift:4952`) only repeat the generated comment for the settings count.

## Slim-row shape

### Resident (phase 1b)

Identity and ordering: `ID`, `CreatedAt`, `UpdatedAt`, `NameUpdatedAt`, `Revision`, `Name`, `OriginalPrompt`, `ForkLabel`, `IsSubagent`.
Lineage and row facts: `ParentSessionID`, `JobTreeRootSessionID`, `Origin`, `Model`, `ProfileID`, `ACPHarness`, `Manager`, `LastMessage`, `LastTurnEndedAt`, `TurnCount`, `AcceptedInputTurns`, `ObservedBy`.
Project: `EnvInfo.WorkingDir`, `EnvInfo.GitBranch`, `WorktreePath`, `WorktreeManaged`, `WorktreeRestoreRoot`.
Locator: `StateDir` (already on `PastEntry`, not on `SessionMeta`).

`Revision`, `UpdatedAt`, and `NameUpdatedAt` stay because `metaNewer` (past.go:1779-1804) orders a lazy load against the row it refines. `ObservedBy` stays because `rootFingerprint` hashes it; the alternative is computing the fingerprint at publish time and storing its per-row contribution, which is not worth a second representation.

### Loaded on demand (from `<StateDir>/sessions/<ID>.meta.json`)

`Config` (1,807 B average), `EnvInfo` minus `WorkingDir`/`GitBranch`, `Goal`, `Skills`, `PinnedNote`, `HumanNote`, `AgentNote`, `SessionURLs`, `EnvContext`, `LaunchEnvBaseline`, `LaunchSystemPrompt`, `CumulativeUsage`, `WorkMillis`, `LastInputTokens`/`LastInputMeasuredLen`/`LastInputAnchor`/`LastInputTarget`, `ContextWindow`/`ContextWindowSource`, `DivergenceTurn`, `NameSource`, `MemorySaveUnavailable`, `CheapModel`, `VisionModel`, `JobTreeRevision`, `ScratchTempDir`/`ScratchTreeRootID`/`ScratchDirSessionID`, `TurnBudgetWarningEmitted`.

The loader is `schema.LoadSessionMeta`, already the refresh path (`RefreshOne`, past.go:630-643) and the probe path (`probeOne`, past.go:1675-1721). It needs no transcript read. `StateDir` is preserved by every writer (`UpdateMeta` past.go:556, `RefreshOne`, rename).

### Per-row estimate

| Shape | Resident string bytes | Headers + struct, both copies | Effective / row | 19,467 rows |
|---|---|---|---|---|
| Today (full meta) | 11,881 | ~2,400 | ~14,300 | ~278 MB (measured) |
| 1b (shown fields + OriginalPrompt) | 3,449 | ~900 | ~4,350 | ~85 MB |
| 1c (shown fields + `Title`, no prompt) | 431 | ~900 | ~1,330 | ~26 MB |

1c adds a precomputed `Title` (truncateTitle/SessionDisplayName, ≤200 runes; ~34 B average for the 16,741 named rows, ≤200 B for the 2,723 prompt-only rows). The bounded full-meta cache adds its own cap (proposal: 64 entries, ~1 MB).

## Milestones

Each phase is independently mergeable and leaves every existing behavior test green. Phases land in order; 1a and 1b are behavior-preserving, 1c carries one product-visible search decision.

### Phase 1a — Row view and explicit meta seam (no storage change, no memory change)

Add `cmd/evener-hub/internal/hubcore/past_row.go` with `PastRow`, `rowFromMeta(meta schema.SessionMeta) PastRow`, and `PastRow.Meta() schema.SessionMeta` (a partial meta carrying only the resident fields, for `BuildTree`'s existing signature); add `Rows() []PastRow`, `Row(id)`/`LookupRow(id)` and `MetaFor(entry PastEntry) (schema.SessionMeta, error)` on `PastIndex`. `Rows` snapshots the same `i.all` under `mu` that `All` does and projects the resident fields; `MetaFor` returns `entry.Meta` unchanged. Migrate every `R` reader above to `Rows`/`Row`; migrate every `D` reader to `MetaFor` so the compiler records which fields are detail-only. `len(cfg.Past.AllMetas())` becomes `Len()`.

Tests to prove it:
- New `TestPastRowCarriesEveryShownMetaField`: reflect over `shownMetaFields` and compare `Rows()` to `All()`; a field added to `SessionMeta` still fails `TestShownMetaFieldsCoverSessionMeta` until classified.
- New `TestPastRowsPreserveOrderAndStateDir`: `Rows()` matches `All()` row-for-row.
- Existing: `TestRootFingerprintMovesForEveryShownField`, `TestShownMetaFieldsCoverSessionMeta`, `TestPastIndexRootIndexIsCachedPerGeneration`, `TestRootIndexAgreesWithTreeOnForkOriginalWithSeveralChildren`, all `TestPastIndex_RecentProjectDirs_*`, `TestHubSearchBoundsThePastFetch`, `TestHubSearchFindsAScopedMatchPastThePageSize`, `TestHubSearchLivePromptMatchUsesTheFTSRule`, the `TestPastRootSignal_*` set, `TestPastIndexWithoutStateGlobIsEmpty`, `TestPastIndexFindRejectsAnInvalidID`, and the navigation/tree/search suites.

Why safe alone: no field leaves memory and no accessor changes its answer. A missed resident field would be caught by `TestPastRowCarriesEveryShownMetaField`, and a detail reader that keeps using `MetaFor` still gets the same struct it gets today. The phase is reversible by deleting the row view.

### Phase 1b — Slim storage flip (the bulk of the saving)

Change the index's stored type from `PastEntry` with a full `Meta` to a slim record (`PastRow` + `StateDir`). `scanAll` still calls `schema.ListSessionMetas` and still feeds `publishFTS`/`rootFingerprint` from the full metas, then keeps only rows. `Find`/`Lookup`/`FindIndexed` return the slim entry; `MetaFor` calls `schema.LoadSessionMeta`, with errors surfaced rather than converted to an empty meta. `UpdateMeta` takes the full meta it is given today and reduces it to a row; `foldOne` does the same after `probeOne`.

Tests to prove it:
- New `TestSlimRowsDoNotRetainDetailFields`: build a meta with a large `Config`/`Skills` payload, `Rebuild`, and assert the retained row carries only resident fields (reflect the stored type, not a copy).
- New `TestMetaForLoadsTheOnDiskRevision`: rewrite `meta.json` after `Rebuild`, assert `MetaFor` returns the new revision and the row keeps the indexed one.
- New `TestMetaForUnreadableMetaIsNotAbsence`: corrupt/remove the file; assert `MetaFor` errors and `Find` does not evict on an indeterminate miss.
- New `TestMetaForDoesNotHoldTheIndexLock`: block the loader (test seam) and assert `Rows`/`Rebuild` still proceed.
- Existing: the full `app_threadread_test.go`, `app_search_test.go`, `project_delete_test.go`, `web_api_tree_test.go`, `app_rename_test.go`, `app_models_test.go`, `app_rpc_test.go`, `past_sweep_test.go`, `history_*` and `doc_*` suites; `TestPastRootSignal_StalePublisherDoesNotFireOrRegress` pins the publisher/generation rules.
- Re-profile the live hub before and after with the 2026-12-07 method; expected resident `PastIndex` in-use ≈ 85 MB at 19.5k rows.

### Phase 1c — Prompt eviction, `Title`, bounded cache (optional; one product decision)

Drop `OriginalPrompt` from the row and store `Title` (the exact `nodeTitle`/`truncateTitle` output). Add a bounded full-meta cache to `MetaFor` (64 entries, keyed by ID + `Revision`, cleared by `UpdateMeta`/`evict`/`Rebuild` generation). `rootFingerprint` hashes `Title` instead of `OriginalPrompt`; a prompt-only write on a named session no longer fires `onRootChange`. The only writer of `OriginalPrompt` outside tests is the ACP import at internal/acpbridge/store.go:442, which sets it once when the session record is created, so a named session's change to `Title` is what a rename or first prompt actually produces.

The decision to take before landing: in-memory `matches` can no longer substring-match `OriginalPrompt`. The FTS mirror (`past_sessions_fts.original_prompt`, past.go:811-820) still token-prefix-matches it, but `Search`'s memory fallback loses infix prompt matches when the mirror is stale or absent. Options: (a) accept FTS-only prompt matching and pin it in a test; (b) keep `OriginalPrompt` resident and take only the 1b saving; (c) load on demand for fallback matches (O(index) disk reads — reject).

Tests to prove it:
- New `TestRootFingerprintTracksRowTitle` and an updated `TestRootFingerprintMovesForEveryShownField` over the row field set.
- New `TestSearchPromptMatchUsesTheFTSMirror` for the chosen option, plus a test that an absent mirror still returns title/name/ID/working-dir matches.
- New `TestMetaCacheIsBoundedAndInvalidated`.
- Existing search tests and `TestHubSearchLivePromptMatchUsesTheFTSRule`.

## Risks and mechanisms

1. **Readers running while a row slims.** The index already publishes immutable snapshots: `all` is replaced, never mutated, and swapped under `mu` (past.go:274-294, 530-536, 1755-1763). A reader holding a row keeps its values; that is today's snapshot semantic. The new hazard is disk I/O under `mu`. `MetaFor` must load outside the lock, exactly as `RecentProjectDirs` stats outside it (past.go:1427-1455). Use per-ID `singleflight` or a mutex-keyed loader so a burst of detail reads for one session reads the file once; a cache entry is valid only while the row's `Revision` matches.
2. **Consistency with the durable session store.** `meta.json` is authoritative and the index is derived (S10). A lazy load may see a newer revision than the row; detail reads should serve the file they read and let the next `RefreshOne`/`Rebuild` move the row. `UpdateMeta`/`foldOne` keep `metaNewer`'s `Revision`/`UpdatedAt`/`NameUpdatedAt` comparison so a stale rename cannot regress a row. An unreadable meta is not evidence of deletion: only `Find`'s definitive-absence path evicts (past.go:1499-1572), and `MetaFor` returns the error for the caller to surface.
3. **Resume and navigation paths that read full metas.** `app_threadread.go` (resume payload), `app_threadlist.go` (per-listed-thread summary), `acp_archive.go` (harness profile), `app_rename.go`, `app_mutation_status.go`, and `scratch_serve.go`/`project_delete.go` (scratch identity) are the detail set. Each request loads one meta per row it answers for, never the whole index; `app_transcripts.go` is the exception, already O(all transcripts) before this plan because it resolves each transcript's thread. `web_api_tree.go` stays on rows; if a tree path needs a detail field it must add it to the resident set and to `shownMetaFields`, not call `MetaFor` in a loop.
4. **Search semantics after 1c.** The FTS mirror is the prompt-text owner. The memory scan remains the fallback for title/name/ID/working-dir. Do not land 1c without choosing option (a) or (b) above and pinning the choice in a behavior test.
5. **Fingerprint and `onRootChange`.** The fingerprint's input set is a documented contract (`shownMetaFields`). 1b keeps it identical because it still has the full meta at publish time and the row carries every shown field. 1c must redefine the input set and update the test that asserts each listed field moves the hash; otherwise `onRootChange` silently stops firing for a real row change.
6. **Rebuild peak, not just retention.** `scanAll` already decodes every meta on every sweep (past.go:375); slimming does not lower that peak, it lowers what survives the swap. Keep the sweep's existing one-meta-at-a-time loop; do not accumulate decoded metas.
7. **Deletion and eviction.** `evict` publishes a fingerprint from the rows (past.go:1610-1638), so every field it hashes must be resident in 1b/1c. `project_delete`'s `ConfirmAbsent` and tombstone path are unchanged; `ScratchTempDir` becomes a load, and its call site already tolerates an empty answer (project_delete.go:674-678).
8. **Tests that assert `Find(...).Meta`.** Phase 1b intentionally breaks them at compile time so no reader silently reads a zeroed detail field. Convert them to `MetaFor` in the same phase; a runtime test that still expects a dropped field is a missed migration, not a regression to patch around.

## Phase 1a work order

- [ ] **Step 1:** Add `past_row.go` with `PastRow`, `rowFromMeta`, `Rows`, `Row`, `Len`, `MetaFor` returning `entry.Meta`; write `TestPastRowCarriesEveryShownMetaField` and `TestPastRowsPreserveOrderAndStateDir`; run them red.
- [ ] **Step 2:** Migrate the `R` readers: `web_api_tree.go`, `navigation_service.go`, `app_search.go`, `app_threadlist.go`, `app_restart_required.go`, `app_models.go`, `app_rpc.go` (`RecentProjectDirs`), `app_rpc_settings_overview.go`, `app_daemons.go`, `app_threadlifecycle.go`, `main_background.go`, and the `hubcore` ordering/root/fingerprint helpers. `web_api_tree.go` builds its `[]schema.SessionMeta` from `Rows()` so `BuildTree` keeps its signature.
- [ ] **Step 3:** Migrate the `D` readers to `MetaFor`: `app_threadread.go`, `acp_archive.go`, `app_rename.go`, `app_mutation_status.go`, `scratch_reconcile.go`, `scratch_serve.go`, `app_transcripts.go`, and `project_delete.go` for `ScratchTempDir` only (project resolution stays on `Rows`/`EffectiveWorkingDir` so it never loads a meta per row). Compile; every `entry.Meta` that remains is a missed call site.
- [ ] **Step 4:** `go test ./cmd/evener-hub/internal/hubcore ./cmd/evener-hub -run 'Past|Tree|Search|Thread|Project|Scratch|Doc|History' -count=1` → PASS. Run `go test ./cmd/evener-hub/internal/hubcore -count=1 -race` for the publisher/generation tests.
- [ ] **Step 5: Commit** `refactor(hub): give the past index a slim row view`.

Phase 1a's deliverable is the explicit row/meta split, not a smaller heap. It is safe to land alone because the stored data, the snapshot semantics, the accessor answers, and the FTS mirror are all unchanged; it converts the later storage flip into a compile-checked, mechanical change.

# PastIndex Slim Rows Phase 1a Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the hub's retained `schema.SessionMeta` per past session with a slim resident row, and load the full meta from `meta.json` only for detail reads. Target: the `PastIndex` heap share drops from ~278 MB to ~85 MB at today's 19.5k sessions.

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
| `app_search.go:83-414,440` | `MatchIDs`, `RootIndex`, `SearchAdmitted`, `Find`, `Lookup`, `All`, `pastTitle` | ID, Name, OriginalPrompt, EnvInfo.WorkingDir, CreatedAt, UpdatedAt, IsSubagent, ParentSessionID; `pastTitle` (app_search.go:232-237) loads the saved meta fresh and falls back to the row | R + direct load |
| `app_threadlist.go:237,458` | `Search`, `Find` → `pastEntryThreadForList` | resident: ID, Name, OriginalPrompt, EnvInfo.WorkingDir, ParentSessionID, IsSubagent, CreatedAt/UpdatedAt, ACPHarness, ProfileID, Model, Manager, ForkLabel; detail: Goal, HumanNote, AgentNote, SessionURLs, CumulativeUsage, WorkMillis | R + per-page D |
| `app_threadread.go` | `Find` via `pastEntryForRead`; full thread projection | all fields: ProfileID, Model, Config (ReasoningEffort, Sandbox, SandboxNet, SkillsDirs, PluginDirs), DivergenceTurn, Goal, HumanNote, AgentNote, SessionURLs, CumulativeUsage, WorkMillis, VisionModel, EnvInfo (WorkingDir, GitBranch, GitOriginURL), Description, AllowedTools, JobTreeRootSessionID, ScratchTempDir | D |
| `app_restart_required.go:119-179` | `Find`/`pastEntryForRead` walk | IsSubagent, JobTreeRootSessionID, ParentSessionID, ID; full meta for the persisted descriptor | R + D |
| `app_transcripts.go:81-89` | `Rebuild`, `All`, `TurnCount`, `pastEntryThread` | target identity from rows: ID, ParentSessionID, IsSubagent, Name, OriginalPrompt, Status, TurnCount, StateDir; `AgentNickname` only for a target with no name and no prompt | R (one meta load only on that fallback) |
| `app_session_activity.go:19-51` | `PastEntry` parameter | ID, StateDir | R |
| `session_reads.go:580-626` | `PastEntry` parameter | ID, StateDir | R |
| `session_controls.go:178-184` | `PastEntry` parameter | ID, StateDir | R |
| `session_tools.go:857` | `pastEntryForRead` | ID, StateDir | R |
| `app_sources.go:284,576` | `pastEntryForRead` readiness; ownership ancestry walk | ID, IsSubagent, JobTreeRootSessionID, ParentSessionID, StateDir | R |
| `acp_archive.go:11-81` | `Find`/`pastEntryForRead` | ACPHarness, EnvInfo.WorkingDir, StateDir; `acpbridge.ProfileForSession` (internal/acpbridge/store.go:80-100) reads only `ID` and `ACPHarness` | R |
| `app_daemons.go:243-245` | `Find` | Name | R |
| `app_threadlifecycle.go:329-1945` | `Find`, `Rebuild` | ProfileID, Model | R |
| `app_rename.go:59-130` | `Find`, `UpdateMeta` | `Find` supplies ID/StateDir and the ACP ownership check; the rename reads `meta.json` directly before and after the save, so it never uses `MetaFor` | R + direct load |
| `app_models.go:59` | `RecentModels` | ProfileID, Model, IsSubagent | R |
| `app_rpc.go:1248-1263,2274` | `pastEntryForRead`, `RecentProjectDirs` | ID; EnvInfo.WorkingDir, IsSubagent, WorktreeManaged, WorktreeRestoreRoot | R |
| `app_rpc_settings_overview.go:53` | `len(AllMetas())` | none (count only) | R |
| `app_jobs.go:64-107` | `pastEntryForRead` | ID, StateDir | R |
| `app_tasks.go:83-87` | `pastEntryForRead` | ID, StateDir | R |
| `app_mutation_status.go:49-56` | `savedEntryForRead` | StateDir, ID; `ReadPersistedClientMutationStatus` takes the state dir and ID | R |
| `app_session_delete.go:40-47` | `Find` | StateDir | R |
| `project_delete.go:195-681` | `All`, `ConfirmAbsent`, `StateGlob`, `FindIndexed` | EffectiveWorkingDir (`WorkingDir`/`Worktree*`), IsSubagent, ParentSessionID, JobTreeRootSessionID, ScratchTempDir (deletion runs after `meta.json` is removed, project_delete.go:729 then 771), StateDir, ID | R |
| `scratch_reconcile.go:54-61` | `All` | ScratchTempDir, for every indexed session | R |
| `scratch_serve.go:33-35` | `FindIndexed` | ScratchTreeRootID, ScratchDirSessionID, JobTreeRootSessionID, IsSubagent, ID, ScratchTempDir | R + D |
| `doc_serve.go:299-306,665-684` | `Find`, then `LoadSessionMeta` inside the deletion fence | StateDir, ID; then the current saved `EnvInfo.WorkingDir` | R + direct load |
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
Project: `EnvInfo.WorkingDir`, `EnvInfo.GitBranch`, `WorktreePath`, `WorktreeManaged`, `WorktreeRestoreRoot`, `ScratchTempDir`.
Locator: `StateDir` (already on `PastEntry`, not on `SessionMeta`).

`ScratchTempDir` stays resident because one reader needs it for many rows and another after the metadata is gone: `recordedScratchTempDirs` (scratch_reconcile.go:54-61) enumerates every session's daemon temp dir each pass, and project deletion removes `meta.json` (project_delete.go:729) before calling `recordedScratchTempDir` (project_delete.go:771), which reads `FindIndexed(...).Meta.ScratchTempDir` (project_delete.go:677-678). A lazy load there would silently stop removing scratch trees whose daemon used a different `TMPDIR`.

`Revision`, `UpdatedAt`, and `NameUpdatedAt` stay because `metaNewer` (past.go:1779-1804) orders a lazy load against the row it refines. `ObservedBy` stays because `rootFingerprint` hashes it; the alternative is computing the fingerprint at publish time and storing its per-row contribution, which is not worth a second representation.

### Loaded on demand (from `<StateDir>/sessions/<ID>.meta.json`)

`Config` (1,807 B average), `EnvInfo` minus `WorkingDir`/`GitBranch`, `Goal`, `Skills`, `PinnedNote`, `HumanNote`, `AgentNote`, `SessionURLs`, `EnvContext`, `LaunchEnvBaseline`, `LaunchSystemPrompt`, `CumulativeUsage`, `WorkMillis`, `LastInputTokens`/`LastInputMeasuredLen`/`LastInputAnchor`/`LastInputTarget`, `ContextWindow`/`ContextWindowSource`, `DivergenceTurn`, `NameSource`, `MemorySaveUnavailable`, `CheapModel`, `VisionModel`, `JobTreeRevision`, `ScratchTreeRootID`/`ScratchDirSessionID`, `TurnBudgetWarningEmitted`.

The loader is `schema.LoadSessionMeta`, already the refresh path (`RefreshOne`, past.go:630-643) and the probe path (`probeOne`, past.go:1675-1721). It needs no transcript read. `StateDir` is preserved by every writer (`UpdateMeta` past.go:556, `RefreshOne`, rename).

### Per-row estimate

| Shape | Resident string bytes | Headers + struct, both copies | Effective / row | 19,467 rows |
|---|---|---|---|---|
| Today (full meta) | 11,881 | ~2,400 | ~14,300 | ~278 MB (measured) |
| 1b (shown fields + OriginalPrompt + ScratchTempDir) | ~3,455 | ~900 | ~4,355 | ~85 MB |

Prompt eviction would put the floor near 26 MB, but it cannot land as a storage-only change: see the deferred phase below. The FTS mirror's `published` baseline is not extra retention once it holds the same row slice as `all` (past.go:893), so 1b's ~85 MB counts each row's strings once.

## Milestones

Each phase is independently mergeable and leaves every existing behavior test green. Phases land in order. 1a and 1b are behavior-preserving and need no product decision; prompt eviction is deferred out of this plan because it changes search semantics on the ordinary path.

### Phase 1a — Row view and explicit meta seam (no storage change, no memory change)

Add `cmd/evener-hub/internal/hubcore/past_row.go` with `PastRow`, `rowFromMeta(meta schema.SessionMeta) PastRow`, and `PastRow.Meta() schema.SessionMeta` (a partial meta carrying only the resident fields, for `BuildTree`'s existing signature); add `Rows() []PastRow`, `Row(id)`/`LookupRow(id)` and `MetaFor(entry PastEntry) (schema.SessionMeta, error)` on `PastIndex`. `Rows` snapshots the same `i.all` under `mu` that `All` does and projects the resident fields; `MetaFor` returns `entry.Meta` unchanged. Migrate every `R` reader above to `Rows`/`Row`; migrate every `D` reader to `MetaFor` so the compiler records which fields are detail-only. `len(cfg.Past.AllMetas())` becomes `Len()`. Three readers stay outside the seam: `app_rename.go`, `doc_serve.go`'s `sessionCWD`, and `app_search.go`'s `pastTitle` already load `meta.json` themselves and must keep doing so, because each needs a write, a working-directory change, or a rename that the last refresh has not seen.

Tests to prove it:
- New `TestPastRowCarriesEveryShownMetaField`: reflect over `shownMetaFields` and compare `Rows()` to `All()`; a field added to `SessionMeta` still fails `TestShownMetaFieldsCoverSessionMeta` until classified.
- New `TestPastRowsPreserveOrderAndStateDir`: `Rows()` matches `All()` row-for-row.
- Existing: `TestFingerprintMovesWhenAnyShownFieldChanges`, `TestShownMetaFieldsCoverSessionMeta`, `TestPastIndexRootIndexIsCachedPerGeneration`, `TestRootIndexAgreesWithTreeOnForkOriginalWithSeveralChildren`, all `TestPastIndex_RecentProjectDirs_*`, `TestHubSearchBoundsThePastFetch`, `TestHubSearchFindsAScopedMatchPastThePageSize`, `TestHubSearchLivePromptMatchUsesTheFTSRule`, the `TestPastRootSignal_*` set, `TestPastIndexWithoutStateGlobIsEmpty`, `TestPastIndexFindRejectsAnInvalidID`, and the navigation/tree/search suites.

Why safe alone: no field leaves memory and no accessor changes its answer. A missed resident field would be caught by `TestPastRowCarriesEveryShownMetaField`, and a detail reader that keeps using `MetaFor` still gets the same struct it gets today. The phase is reversible by deleting the row view.

### Phase 1b — Slim storage flip (the bulk of the saving)

Change the index's stored type from `PastEntry` with a full `Meta` to a slim record (`PastRow` + `StateDir`). `scanAll` still calls `schema.ListSessionMetas` once per project, which decodes and sorts that project's metas (`agent/schema/snapshot.go:607-619,915-957`); `scanAll` projects the batch into rows, releases the full metas, and moves to the next project. Rebuilds therefore still hold one project's decoded metadata at their peak, never the whole history. `publishFTS` and `rootFingerprint` run on the projected rows, not on the full metas: `publishFTS` keeps its argument as `i.published` (past.go:893), so handing it full metas would leave the whole history reachable through the FTS baseline. Publishing the same row slice that becomes `all` keeps one copy, and the delta path needs only `ID`, `Name`, `OriginalPrompt`, `EnvInfo.WorkingDir`, and `StateDir` (ftsRowEqual, past.go:914-920), all resident. `Find`/`Lookup`/`FindIndexed` return the slim entry; `MetaFor` calls `schema.LoadSessionMeta` outside the index lock, with errors surfaced rather than converted to an empty meta. `UpdateMeta` takes the full meta it is given today and reduces it to a row; `foldOne` does the same after `probeOne`, which still decodes one file at a time (past.go:375-413, 1675-1721).

The thread-list summary (`pastEntryThreadSummary`, app_threadread.go:1840-2005) needs detail fields for the rows it answers, and Manager discovery asks for the whole roster before paging (`session_reads.go:48-50` sets `Limit = discoveryRosterLimit`; `app_threadlist.go:237-241` projects every saved candidate). 1b therefore splits that projection in two: a skeleton built from resident rows, which carries every field the filters and the two orders read (ID, SessionID, Name, Preview, CWD, Path, ModelProvider, Profile, `CreatedAt`, `UpdatedAt`, plus `Source: "local"` and the effective `Status.Type` as the full summary computes them: `NotLoaded` unless the roster reports a live subagent state (app_threadread.go:1885-1896), then the restart-required ownership override (app_threadread.go:1967-1976); filters `appThreadMatches` app_threadlist.go:542-574, discovery order `sortDiscoveryThreads` session_reads.go:148-156 by creation time, ordinary list order `AppwireThreadLess` internal/hubcore/session_order.go:20-31,132-145 by update time), then a detail fill via `MetaFor` for the returned page only. Filters and the ordering run on the skeleton before any load; the detail fill must not add or drop rows.

Tests to prove it:
- New `TestSlimRowsDoNotRetainDetailFields`: build a meta with a large `Config`/`Skills` payload, `Rebuild`, and assert that neither the stored rows nor `published` (reachable through a rebuild and a delta write) carries a detail field (reflect the stored types, not a copy).
- New `TestFTSPublishBaselineSharesRows`: after `Rebuild`, assert the published baseline holds rows and a second identical rebuild leaves the FTS table unchanged (same row IDs and content).
- New `TestDiscoveryRosterDoesNotLoadEveryMeta`: with many saved sessions and a discovery page of size k, count `MetaFor` calls through a test seam and assert k, not the roster size.
- New `TestDiscoveryFiltersRunOnRows`: a status-filtered and a source-filtered discovery request each keep the saved rows the full projection keeps, including a saved delegate whose daemon reports restart-required, and paginate identically.
- New `TestMetaForLoadsTheOnDiskRevision`: rewrite `meta.json` after `Rebuild`, assert `MetaFor` returns the new revision and the row keeps the indexed one.
- New `TestTranscriptTargetsReadNoMetas`: a single-session target list with many saved delegates loads metas only for targets that have neither a name nor a prompt.
- New `TestRenamePublishesTheCommittedRevision`: rename through the RPC after `Rebuild` and assert the index serves the saved name and revision without a sweep.
- New `TestMetaForDoesNotHoldTheIndexLock`: block the loader (test seam) and assert `Rows`/`Rebuild` still proceed.
- Existing: the full `app_threadread_test.go`, `app_search_test.go`, `project_delete_test.go`, `web_api_tree_test.go`, `app_rename_test.go`, `app_models_test.go`, `app_rpc_test.go`, `past_sweep_test.go`, `history_*` and `doc_*` suites; `TestPastRootSignal_StalePublisherDoesNotFireOrRegress` pins the publisher/generation rules.
- Re-profile the live hub before and after with the 2026-12-07 method; expected resident `PastIndex` in-use ≈ 85 MB at 19.5k rows.

### Deferred — prompt eviction (not in this plan)

Dropping `OriginalPrompt` from the row is the remaining lever, and it is a search-behavior change, not a storage change. Two blockers, both verified in code:

- **The healthy path loses infix prompt matches.** `Search` merges the FTS result with `searchMemoryMatches` whenever FTS succeeds (past.go:664-673), and `SearchAdmitted` re-checks `matches` for every non-FTS row while streaming (past.go:686-719). `MatchIDs` also runs `matches` before consulting FTS (past.go:1248-1271). The FTS mirror token-prefix-matches, so an interior-word fragment of a first prompt stops matching even with a healthy mirror. Option (a) is therefore a visible product regression, not a stale-mirror edge case.
- **Incremental writes and repairs need the full prompt.** `publishFTS`'s delta compares `OriginalPrompt` against the published baseline (ftsRowEqual, past.go:914-920) and the full repair rewrites the same column. With prompts evicted from rows, the sweep would have to re-read every `meta.json` to compute which FTS rows changed, or the mirror would freeze.

Options if this is ever picked up: (a) accept FTS-only prompt matching on every path and pin it in behavior tests; (b) keep a prompt prefix (say 256 B) resident and document the truncation; (c) give the FTS mirror its own durable change log so the delta never needs the prompt. Each needs a product decision. 1b's ~85 MB stands without any of them.

A bounded full-meta cache was considered for `MetaFor` and is not in this plan: detail reads are one file per request, and a cache adds invalidation paths (rename, tombstone, rebuild generation) that no measured read pattern justifies. Add one only if a profile shows repeated loads of the same session.

## Risks and mechanisms

1. **Readers running while a row slims.** The index already publishes immutable snapshots: `all` is replaced, never mutated, and swapped under `mu` (past.go:274-294, 530-536, 1755-1763). A reader holding a row keeps its values; that is today's snapshot semantic. The new hazard is disk I/O under `mu`. `MetaFor` must load outside the lock, exactly as `RecentProjectDirs` stats outside it (past.go:1427-1455), and a detail read is one `LoadSessionMeta` with no cache or per-ID coalescer in the path.
2. **Consistency with the durable session store.** `meta.json` is authoritative and the index is derived (S10). A lazy load may see a newer revision than the row; detail reads should serve the file they read and let the next `RefreshOne`/`Rebuild` move the row. `UpdateMeta`/`foldOne` keep `metaNewer`'s `Revision`/`UpdatedAt`/`NameUpdatedAt` comparison so a stale rename cannot regress a row. An unreadable meta is not evidence of deletion: only `Find`'s definitive-absence path evicts (past.go:1499-1572), and `MetaFor` returns the error for the caller to surface.
3. **Resume and navigation paths that read full metas.** `app_threadread.go` (resume payload), the thread-list summary's detail fill (app_threadlist.go), `app_rename.go` (its own before/after save reads, which must hit disk), and `scratch_serve.go` (scratch tree identity) are the detail set. A request loads one meta per row it returns, never the whole index. `app_transcripts.go` rebuilds the index and then projects every entry before `addTarget` decides whether it is a target for the requested ref (app_transcripts.go:81-89), so it must build `appwire.ThreadTranscriptTarget` from the resident row (ref, ID, Name/Preview, status, `TurnCount`) and load a meta only for the rare target with neither name nor prompt; calling the full thread projection there would read roughly 19.5k files to answer one session's list. `web_api_tree.go` stays on rows; if a tree path needs a detail field it must add it to the resident set and to `shownMetaFields`, not call `MetaFor` in a loop. `acp_archive.go` and `app_mutation_status.go` move to rows unchanged: `acpbridge.ProfileForSession` reads only `ID` and `ACPHarness` (internal/acpbridge/store.go:80-100), and mutation status takes the state dir and ID.
4. **Search semantics if prompts are ever evicted.** The FTS mirror would become the only prompt-text owner, and today both `Search` and `MatchIDs` treat the memory substring match as part of the healthy answer (past.go:664-673, 1248-1271). The deferred phase above names the options; 1b keeps `OriginalPrompt` resident and changes no search answer.
5. **Fingerprint and `onRootChange`.** The fingerprint's input set is a documented contract (`shownMetaFields`). 1b keeps it identical because it publishes from rows that carry every shown field, so the hash input is unchanged. Any later prompt eviction that drops a shown field must redefine the input set and update the test that asserts each listed field moves the hash; otherwise `onRootChange` silently stops firing for a real change.
6. **Rebuild peak, not just retention.** `scanAll` decodes every meta on every sweep, one project's batch at a time, because `ListSessionMetas` returns that project's full slice (past.go:375-413; agent/schema/snapshot.go:607-619,915-957). Slimming does not lower that per-project peak; it lowers what survives the swap. Project each batch and drop it before the next project; do not keep decoded metas across projects.
7. **Deletion and eviction.** `evict` publishes a fingerprint from the rows (past.go:1610-1638), so every field it hashes must be resident in 1b. `project_delete`'s `ConfirmAbsent` and tombstone path are unchanged; `ScratchTempDir` stays resident because project deletion reads it after removing `meta.json` (project_delete.go:729 then 771), and scratch reconciliation enumerates it across every row.
8. **Tests that assert `Find(...).Meta`.** Phase 1b intentionally breaks them at compile time so no reader silently reads a zeroed detail field. Convert them to `MetaFor` in the same phase; a runtime test that still expects a dropped field is a missed migration, not a regression to patch around.

## Phase 1a work order

- [ ] **Step 1:** Add `past_row.go` with `PastRow`, `rowFromMeta`, `Rows`, `Row`, `Len`, `MetaFor` returning `entry.Meta`; write `TestPastRowCarriesEveryShownMetaField` and `TestPastRowsPreserveOrderAndStateDir`; run them red.
- [ ] **Step 2:** Migrate the `R` readers: `web_api_tree.go`, `navigation_service.go`, `app_search.go`, `app_threadlist.go`, `app_restart_required.go`, `app_models.go`, `app_rpc.go` (`RecentProjectDirs`), `app_rpc_settings_overview.go`, `app_daemons.go`, `app_threadlifecycle.go`, `main_background.go`, `acp_archive.go`, `app_mutation_status.go`, `project_delete.go`, `scratch_reconcile.go`, the saved-target loop in `app_transcripts.go`, and the `hubcore` ordering/root/fingerprint helpers. `web_api_tree.go` builds its `[]schema.SessionMeta` from `Rows()` so `BuildTree` keeps its signature.
- [ ] **Step 3:** Migrate the `D` readers to `MetaFor`: `app_threadread.go`, `scratch_serve.go`, and the thread-list detail fill. `app_transcripts.go` builds its saved-target list from `Rows()` instead, and `app_rename.go` keeps its two `loadSessionMetaForRename` reads (before and after the save at app_rename.go:74-88) because the post-save reload must see the committed revision; only its locator and ACP ownership check come from the row. `app_search.go`'s `pastTitle` (app_search.go:232-237) keeps its fresh load with the row as its fallback, so a title renamed after the last refresh still matches a live search. `doc_serve.go`'s `sessionCWD` (doc_serve.go:672-684) likewise keeps its direct `schema.LoadSessionMeta` inside the deletion fence, because a working-directory change saved after the last refresh must be visible to relative document links (`TestDocFile_ArchivedRootBypassesWarmPastMetadata` pins that). `acp_archive.go`, `app_mutation_status.go`, `project_delete.go`, and `scratch_reconcile.go` stay on `Rows` because every field they read is resident. Compile; every `entry.Meta` that remains is a missed call site.
- [ ] **Step 4:** `go test ./cmd/evener-hub/internal/hubcore ./cmd/evener-hub -run 'Past|Tree|Search|Thread|Project|Scratch|Doc|History' -count=1` → PASS. Run `go test ./cmd/evener-hub/internal/hubcore -count=1 -race` for the publisher/generation tests.
- [ ] **Step 5: Commit** `refactor(hub): give the past index a slim row view`.

Phase 1a's deliverable is the explicit row/meta split, not a smaller heap. It is safe to land alone because the stored data, the snapshot semantics, the accessor answers, and the FTS mirror are all unchanged; it converts the later storage flip into a compile-checked, mechanical change.

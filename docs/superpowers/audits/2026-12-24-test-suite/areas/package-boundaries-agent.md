# Package boundaries: `package agent`

Measured at e07fce9ff7 (2026-12-24). Read-only study; no tests or repo builds were run.

An adversarial check re-ran the type-check and recounted. The size, coupling and test-class numbers reproduced. Of the seven proposals, two are confirmed (project naming, and memory as a question), four are partial, and one is refuted. The first version missed the test helpers that moved tests share with tests that stay.

## Verdict on the hypothesis

Jesse's hypothesis: tests pile up in the flat directory because the modules are not factored well enough for tests to live inside them.

**True for `Session`, false for most of what moving code could fix.**

- **True at the root.** `Session` has 1,644 methods (51k lines with its type) and 399 fields that production code references. It sits in one strongly connected group of 220 declarations and 82k of the package's 138k declaration lines. Anything in that group can only be tested in `agent`. 5,643 of 9,643 tests (52% build a Session, 7% more touch one) live here because of it, and they hold 58% of the test lines.
- **False as "no modules exist".** 40% of production lines (56k) never reach `Session`. The module already has 62 subpackages, 61 with their own tests. Yet only 27% of tests (2,570, 78k lines) use only that Session-free code. 1,969 of them stay inside one cluster, led by transcript reading (496), jobs (317), session core (246) and delegates (224). For all but transcript reading, the obstacle is the production coupling around the free code, not the tests.
- **Partly true for a few clusters.** Transcript viewing, project naming, tool-call repair and the workspace scan are real modules stuck in the wrong place.
- **Some tests are simply misplaced.** 379 name no `agent` symbol at all, but 75 of those are source audits or harness checks, and many others lean on `agent`'s test helpers. About 124 can move as they are. That is filing, not factoring.

**The other real cause is how the tests are written.**

- 4,468 of the 4,981 Session-building tests go through the unexported `testConfig` / `SessionConfig.testOnly` / `clock` seam (`agent/session_config.go:402`, `agent/session_testhooks.go:22`).
- 4,023 name unexported symbols in their own body. Only 139 use no unexported symbol even through helpers.
- Go lets a test see unexported symbols only from the same directory, so these stay put however production is split.
- Test helpers are shared across the whole package. Even tests that touch only one cluster often build their fixtures with helpers from another cluster's test file.

**What extraction buys.** The survivors together remove at most 52 of 1,292 test files (4%) and about 27k of 478k test lines (6%). Without transcript viewing (6), which still has hard blockers, it is 16 files and 7.6k lines. Do them for the boundaries. They will not make the directory look small.

The clutter is mostly file count: the median test file is 199 lines and 639 of 1,276 are under 200. 123 of 1,292 files carry a coverage label, which AGENTS.md bans. (113 have "fuzz" in the name, which is allowed.) Since the October audit's base (7887662c9f) the package went from 958 to 1,292 test files and from 176 to 267 production files, partly from the approved file splits.

## How this was measured

A scratch Go program type-checked the package from source (`go list -deps -test -tags evenerfuzz`, then `go/types`) with zero type errors in the package itself. One external test file, `session_frontier_resolutions_wire_test.go`, had one unresolved import. It covers 265 production and 1,276 test files on darwin; files for other platforms or the `eval` tag are not counted. It is not kept.

- **Lines** are declaration lines with doc comments (138k production, 478k test). Raw `wc -l` gives 149.5k and 517.8k; the gap is imports, blank lines and floating comments.
- **Session group**: a type and all its methods count as one node, because Go keeps them in one package. "Free" means not in the group and not depending on it.
- **A test "can move"** when every `agent` symbol it reaches, through its helpers too, is in the moved set. Calls through interfaces or function values are not followed, so treat the counts as estimates. The compiler decides.
- Clusters are by filename prefix. A few files could sit in either of two clusters.

## Clusters

"Fields" is Session fields touched, then how many no other cluster touches. "Out" and "in" count unexported symbols (fields and methods included) crossing the cluster edge.

| Cluster | Files | Lines | In Session group | Free | Session methods | Fields | Out | In |
|---|--:|--:|--:|--:|--:|--:|--:|--:|
| session core (init, turn loop, model call, events) | 45 | 26,153 | 18,945 | 7,193 | 493 | 252 / 90 | 575 | 427 |
| delegates | 42 | 23,845 | 19,716 | 4,129 | 155 | 75 / 23 | 457 | 303 |
| jobs, shell, activity | 31 | 18,093 | 8,671 | 9,304 | 100 | 31 / 8 | 320 | 277 |
| client mutations, queue | 11 | 9,082 | 3,916 | 5,166 | 140 | 44 / 19 | 111 | 142 |
| watch | 15 | 8,605 | 5,601 | 2,993 | 29 | 15 / 2 | 136 | 161 |
| tool dispatch | 18 | 7,629 | 4,315 | 3,260 | 153 | 73 / 8 | 315 | 187 |
| transcript reading | 15 | 7,610 | 79 | 7,531 | 4 | 6 / 0 | 44 | 71 |
| worktree | 18 | 7,602 | 5,574 | 2,028 | 135 | 38 / 15 | 92 | 83 |
| attention | 4 | 3,502 | 2,437 | 1,065 | 83 | 38 / 10 | 130 | 83 |
| skills | 8 | 3,396 | 2,480 | 916 | 55 | 20 / 2 | 42 | 59 |
| code mode host | 4 | 3,335 | 1,880 | 1,455 | 25 | 18 / 2 | 80 | 13 |
| compaction, history | 13 | 3,287 | 2,237 | 1,049 | 60 | 47 / 10 | 93 | 47 |
| find and file tools | 3 | 2,929 | 136 | 2,793 | 4 | 5 / 0 | 32 | 16 |
| ask, communicate | 4 | 2,216 | 763 | 1,453 | 40 | 20 / 1 | 73 | 55 |
| notes | 7 | 2,037 | 641 | 1,396 | 33 | 13 / 0 | 43 | 33 |
| hub tools | 6 | 1,754 | 904 | 850 | 19 | 14 / 2 | 24 | 9 |
| retirement | 5 | 1,691 | 1,445 | 224 | 19 | 35 / 0 | 59 | 14 |
| prompt and environment | 8 | 1,641 | 316 | 1,325 | 10 | 14 / 0 | 32 | 18 |
| memory | 2 | 1,348 | 1,014 | 334 | 43 | 19 / 13 | 25 | 22 |
| goal | 3 | 1,327 | 923 | 404 | 38 | 33 / 6 | 45 | 32 |
| task tool | 2 | 1,148 | 137 | 1,011 | 6 | 11 / 1 | 21 | 14 |

83 Session fields are used by three or more clusters. `Session.mu` is used by 20 of 21, `cfg` by 18, `delegateController` by 13, `reg` by 12.

## Tests by what they drive

| Kind | Tests | Lines |
|---|--:|--:|
| Build a Session (`NewSession` / `RestoreSession*`) | 4,981 | 255k |
| Touch a Session without building one | 662 | 23k |
| No Session, but use a type in its group (`jobManager`, `delegateTreeController`) | 1,051 | 30k |
| Only Session-free `agent` code | 2,570 | 78k |
| No `agent` symbol at all | 379 | 10k |

By file: 915 files hold at least one Session test (295 of them mixed), 101 use only the Session group's other types, 186 use only free code, 23 name no `agent` symbol, and 51 hold only helpers.

Tests that touch no Session, by the cluster they mostly exercise: delegates 840, jobs 741, transcript reading 598, session core 359, tool dispatch 275, watch 196, client mutations 147, prompt and environment 103, worktree 83, find and file 71.

## Ranked proposals

| Id | Move | Verdict | Production lines | Tests that move | Whole test files | Risk |
|---|---|---|--:|--:|--:|---|
| 5 | Project naming into its own leaf | confirmed | about 1,670 | 28 (1.6k lines) | 1, plus 2 split | low to medium |
| 1 | Misplaced tests to the packages they test | partial | 0 | 124 (3.0k lines) | 3, plus 29 split | low |
| 2 | Tool-call preparation into `agent/internal/tool` | partial | 639 | 75 (2.1k lines) | 6, plus 8 split | low to medium |
| 3 | Workspace scan into its own leaf | partial | 399 | 32 (1.0k lines) | 6 | low |
| 6 | Transcript viewing into its own package | partial | about 7,700 | at most 675 (19.2k lines) | at most 34, plus 21 split | high |
| 7 | Memory state as a component (design question) | confirmed as a question | up to 1,348 | few | 0 | needs Jesse |

Ids are kept from the first version; 4 is under Refuted. Numbers for 6 assume 2 and 5 have landed.

### What every move has to handle

- **Shared test helpers.** Count of moving tests that call a helper which staying tests also call: 50 of 75 for 2, 7 of 32 for 3, 18 of 28 for 5, 260 of 655 for 6 (88 helpers, 1,090 lines). The usual ones are `realTempDirForTest`, `newStateHome`, `newBucketUnder` and `newBucket`. Put them in one shared test-support package once (`agent/internal/agenttest` exists); do not copy them.
- **`TestMain` isolation.** `agent`'s `TestMain` (`agent/session_tools_worktree_create_test.go:65`) replaces HOME, the XDG directories, the temp directory and the git config. A new package gets none of that. 5 and 6 read the user's state root or run git fixtures, so they need their own `TestMain` built on `sandboxtest` and `gittest`.
- **Fuzz registry.** `scripts/fuzz/fuzz-targets.txt` names each native fuzz target by package. 3 moves two rows and 6 moves 14, two of them with seed corpora under `agent/testdata/fuzz`. Change both in the same PR. Editing anything in `scripts/` also makes CI run every lane.
- **Source audits.** `TestNoBareWallClockDeadlineInAgentTests` (`agent/deadline_audit_test.go:45`) and the lock and steering-kind guards read only the files directly in `agent/`. Files that leave are no longer checked.

### package-boundaries-agent-1: send misplaced tests home (partial)

304 of the 379 tests exercise an `agent` subpackage; the other 75 stay. Leaving out those that mainly test the eval collector, sandbox probe or live-eval harness gives 269. The first version proposed moving nearly all of them. 131 of the 269 use a helper that staying tests also use, so they cannot move as they are.

- **Ready now: 124 tests, 2,960 lines.** They share no helper with staying tests and name only their target package. By target: `task` 44, `internal/tool` 23, `schema` 19, `delegatestore` 11, `events` 10, `plugin` 9, and 8 across seven others.
- `agent/task_store_test.go` is the clearest case: 41 of its 59 tests use only `agent/task`, which already has its own `task_store_test.go`. One name collides (`TestTaskStore_CurrentInProgress`).
- **Name collisions elsewhere:** 6 of the `plugin` candidates and 6 of the `transcript` ones share a name with something already there. Check first whether they are duplicates.
- **Mostly dropped: `provider`.** 50 of its 51 candidates need the shared `testRegistry*` and profile helpers in `agent/profile_testhelpers_test.go`. `mcpconfig` and `hooks` have no movable test at all.
- **Steps:** `task` first, then one PR per target. Tests move whole; compare `scripts/ops/test-inventory.sh` output for both packages.

### package-boundaries-agent-2: tool-call preparation joins `agent/internal/tool` (partial)

`agent/session_tool_repair.go` turns a raw model call into validated arguments. It never touches `Session`, and `Session` calls it once, at `agent/session_tools.go:418`.

- **Home:** `internal/tool`, because it needs `tool.RegisteredTool`. `internal/tool/repair` does not import `internal/tool`, so there is no cycle.
- **Interface:** `PrepareCall` and its result, the change formatter, and the retained-read argument normalizers that `read_transcript` shares. `formatMarkdown` and `retainedReadIncompatibleFields` come along from `session_tools_transcript.go`.
- **Corrected: the four per-tool rules should not move.** The first version said `communicateEnvelopeFor`, `isCanonicalDefaultCommunicateOutputEnvelope`, `refuseJobWatchReceiverArgs` and `rejectUnavailableDelegateSandboxControls` move with it. They are pure, but they pull in 10 more symbols from four files, including the delegate sandbox error type and the job-watch errors. Code that stays also uses nine of these symbols. Moving them would put delegate, watch and communicate policy in the generic tool package. Pass them in instead; `RegisteredTool` already has a per-tool `PreValidate` hook (`agent/session_tools_delegate.go:41`).
- **Tests left behind:** `FuzzSessionToolsAuxExact` and one hub-delegate schema test name two of its internals. Rewrite those two against the result.
- **Steps:** (a) turn the four rules into injected checks in place; (b) move the argument decoders in `session_tool_args.go` (108 lines, no outgoing references); (c) move the preparation code and its tests.

### package-boundaries-agent-3: workspace scan leaf (partial)

`agent/workspace_info.go` has one production caller (`agent/env_info.go:26`), one entry point (`ScanWorkspace`) and no outgoing references. All 32 of its own tests move.

- **Blocker the first version missed:** two registered fuzz programs in other files name its internals. `FuzzAgentMiscProgram` swaps the `workspaceReadDir` and `workspaceEntryInfo` variables (`agent/agent_misc_program_fuzz_test.go:337`). `FuzzWorkspacePromptProgram` calls `walkTree`, `formatTree`, `detectBuildSystem` and two parsers. Move those sections into the new package's tests first; do not export the internals.
- **This touches a ruling.** DECISIONS.md says to skip the envsnapshot extraction. The design record itself left "only `ScanWorkspace` later if wanted" open, and the numbers support that part alone. Jesse should confirm.
- **Steps:** (a) split the two fuzz programs; (b) move to `agent/internal/workspacescan` with its two fuzz registry rows.
- **Leave** `git_snapshot.go`, `project_docs.go` and the prompt files.

### package-boundaries-agent-5: project naming leaf (confirmed)

About 1,600 lines of `agent/session_tools_find.go` answer one question: which project does this saved session belong to. The rest of the package uses three names and one method.

- **Interface:** a resolver constructor and `ProjectName(meta, bucketDir)`. This is the deepest module in the package relative to its interface.
- **No dependency on proposal 4.** It uses three layout helpers. `stateHomeFor` is a one-line wrapper to inline. `symlinkErrorDeep` and `existsNonSymlink` (69 lines) are the shared path guard; move those two into `agent/internal/bucketref`. All 28 tests still move on that basis.
- **Blockers:** 18 of the 28 tests use 8 shared fixture helpers (88 lines). None of the helpers touches the moved code, so they can go to a test-support package. Five tests in two files read resolver internals and also use the find tool; split them or assert on the public result.
- **Steps:** (a) split the resolver into its own file in place; (b) move the path guard and the shared fixtures; (c) move the resolver to `agent/internal/projectname` with its tests and a `TestMain`.

### package-boundaries-agent-6: transcript viewing package (partial)

The render, range, outline, API log, retained-output and find code, plus the `read_transcript` and `find_session_transcripts` tools: 7,540 lines in 11 files with no dependency on `Session`. This is the one extraction that moves a meaningful block of tests.

- **This revisits a ruling.** W2-03 kept `transcriptview` out until its exported surface shrank. The code is now Session-free and `toolDeps` is a struct of functions, so the cycle is gone, but the surface has not shrunk enough: the rest of `agent` uses 34 top-level names plus 29 fields and methods. With the ref and layout helpers from the refuted proposal 4 it is 38. So the ruling still holds today. Do the narrowing first and stop if it stalls.
- **Interface to aim for, 20 names or fewer (a target; nobody has shown it is reachable):** the tool constructors taking a small `Deps` (state dir, session id, current meta, open artifact, flush job output); transcript file reads; retained-output paging and search; local job output lookup. The last two groups account for 16 of the 34 names and serve code mode and the job tools.
- **Cycles to cut:** `toolDeps` becomes the package's own `Deps`; `errJobNotFound` and `jobsDir` go to `internal/jobstore`; `maxJobOutputRetentionBytes` and the two delegate result headers move or are passed in.
- **Stays in `agent`:** the resume half of `transcript_read.go` (from `retainedFrom` at line 158 on), which repairs history and applies attention and skill-compaction receipts, plus `transcript_authorship.go`, `superseded_entries.go`, `atif.go` and `fork_html.go`.
- **Hard blocker: test seams.** `openTranscriptFile` is a package variable. Session-side tests that stay in `agent` replace it to count or fail reads (`agent/history_stub_mint_test.go:498`, `agent/history_stub_readers_test.go:242`, `agent/delegate_resource_bootstrap_test.go:416`, `agent/session_history_hydration_memo_test.go:77`). Moving it would mean exporting a mutable variable just for tests. Give those readers an injected opener first, or leave transcript file reading in `agent`.
- **Helpers:** 23 of the moving tests use three shared helpers (`execRead`, `parseRetainedReadArgs`, `renderToolCardForResult`) that reach its unexported code. Those helpers need splitting.
- **Tests:** 279 tests that name this code stay in `agent`; 243 of them drive a Session. The set still names 141 internals beyond the interface, so some need rewriting against tool output. If that would mean exporting internals for tests, leave those tests' subject behind instead.
- **Steps:** (a) split `transcript_read.go` into file reading and resume, and inject the opener; (b) give the tools their own `Deps`; (c) narrow the retained-output and job-output API in place; (d) recount the interface, and move the package only if it is 20 names or fewer. Steps (a) to (c) are useful even if (d) never happens.

### package-boundaries-agent-7: memory as a component of Session (confirmed as a design question)

Memory is the best candidate for making `Session` smaller. 13 of the 19 fields it uses belong to it alone, including their own lock, `memoryMu` (`agent/session.go:388`). It calls 8 Session methods and exposes 10.

- **Shape:** one owned value holding the environments, baselines, read-page tracking and flights, given an append-turn function, a clock and a tool-availability check.
- **Why it is a question:** the W2-03 design record says Session keeps memory state, and almost no tests would move, because the memory tests drive the tools through a Session. The gain is a smaller `Session` and a pattern to reuse.
- **First step if approved:** group the 13 fields into one type inside `agent`, with no new package. Two methods in `session_memory.go` (`skillAvailableToSession`, `skillAvailability`) are about skills and should not come along.

## Refuted

### package-boundaries-agent-4: one owner for the session-state layout

The proposal moved 11 helpers from `transcript_lookup.go` and `transcript_ref.go` into `agent/internal/bucketref`, as groundwork for 5 and 6.

- **Not needed first.** 5 uses three of the 11 names. 6 can take the rest with it.
- **Mostly wrappers.** `refFor`, `stateHomeFor` and `transcriptPath` each forward to an existing shared function. Inline them; do not move them.
- **The rest is agent policy.** `bucketref` deliberately takes the symlink policy as a parameter and leaves the strict ref parser to the agent. Moving both in blurs that boundary.
- **It breaks a test seam.** `transcriptBucketGlob` would have to move too, and the first version did not list it. `FuzzTranscriptRenderLookupExact` replaces that variable and would stay in `agent`.
- **Poor trade.** 19 tests move, while 24 production files and 115 test files name these helpers directly.

What survives is the two-function path guard, now part of 5.

### Other claims removed

- **"Most Session-free tests name symbols from several clusters."** Recounted: 601 of 2,570 do.
- **"Only test-only changes in a subpackage skip the `agent` lanes."** False. The two agent race lanes and the `nonroot` test lane select by module (`cmd/evener-cilanes/lanes.go:67`), so any reached `agent/...` package runs them.
- **"About 170 files carry a banned label."** That count included fuzz and issue names. AGENTS.md bans sprint, round, pass and coverage labels.

## Keep together: shared state

- **Delegates.** `delegateTreeController` (9.3k lines, 374 methods) is a real state machine with one lock, but 70 of its members name `Session`, and outside code uses 418 of its family's symbols, 366 unexported. 1,407 Session tests reach into it.
- **Jobs and watch.** These two belong together: `jobManager` (7.1k lines) owns the watch maps and their persistence order. Its own reach outward is narrow (10 Session members, 9 controller members, through `stableOwner`, `retirementOwner` and `delegateController`, `agent/jobs.go:66`, `255`, `257`). The blocker is inward: moving the core would need 127 top-level names, and tests left behind name 628 of its unexported symbols. Revisit after the callers stop reading its fields.
- **Client mutations, queue and steering.** One persisted snapshot backs all three. The store is Session-free but needs 102 top-level names.
- **Attention, retirement, goal, compaction, notes, skills.** Each mostly reads other clusters' fields; retirement owns none of the 35 it uses.
- **Worktree.** 15 fields of its own, but 44 of its methods are called from outside. The git mechanics already live in `internal/worktree`.
- **Code mode host.** The engine is already in `internal/codemode`; what remains is the Session adapter.
- **Session namer, retained-output digest, salvage and similar small free files.** They could move, but a package each would exist only to move files.

## Rulings checked

- **W2-13 has landed**: parts B1 to B6 merged on 2026-10-28 and 29 (3b7e462072 to c957365371). The hub `main` package question is therefore due; it is outside this file.
- **W2-03 steps 1 to 3 landed** (`hostresources`, `internal/frontmatter`, `memorypages`), each with its tests beside it. That is the pattern to repeat.
- **W2-05, W2-06 and W2-07 kept delegates, tools and lifecycle in `agent`.** The coupling numbers support that.
- **No proposal** deletes gate tooling, touches `llm`'s public API, or adds an alias.

## What not to expect

- **CI lanes do not change.** `agent` imports every one of these packages, so a production change in one still runs the `agent` tests. A test-only change in a subpackage runs the same agent lanes, because they are chosen by module.
- **To shrink the flat directory itself**, merge small same-topic test files and retire the coverage-named ones. The testing guide's split rule forbids merging inside a split, so that is separate consolidation work.

## Suggested order

Start with the 124 clean tests in 1, `task` first. Then 5 with its shared fixtures, since 6 needs those too. 2 and 3 are independent, and 3 needs Jesse's yes. For 6, do only steps (a) to (c) and recount. Decide 7 separately. Each PR moves tests with the code, checks `go list -deps` for a back-edge to `agent`, updates `testing-budget.json`, the fuzz registry and any docs that name the moved files, and runs `make lint-evenerfuzz`, because about 120 files in `agent/` carry that tag.

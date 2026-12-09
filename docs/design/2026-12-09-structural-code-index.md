# Local Structural Code Navigation Design

Status: Design proposal (2026-12-09). This document evaluates optional, local-only structural symbol navigation for Evener and records the Phase 1 recommendation and evaluation gate before implementation.

## Problem and round-trip evidence

Evener models currently inspect large Go, TypeScript, and Swift repositories through `grep` (`grep_search` on Google profiles, `grep_files` on OpenAI profiles via `agent/internal/tool/wirenames/wirenames.go`), `glob`, `list_dir` (`list_directory`), and `read_file`. Those tools handle arbitrary text reliably, yet symbol-centric navigation pays sequential round trips and context overhead on large monorepos:

1. **Definition hunting among call and test matches.** `DefGrep` (`agent/internal/tool/definitions.go`) defaults to `max_results=100` and `output_mode="content"` (`agent/execenv/local_search.go`). Searching a common identifier returns up to 100 call sites, test mocks, and comments, often truncating at `DefaultGrepMaxResults` (`100` in `agent/execenv/local_search.go`) or `grepRetainedBytes` (`8 MiB` in `agent/execenv/securepath_browse.go`) before surfacing the defining declaration.
2. **Sequential caller-context gathering.** Finding a function's definition, locating its callers, and reading each caller's enclosing function takes 2 to 4 dependent tool turns (`grep` for definition, `read_file` for signature and body, `grep` for callers, and batched `read_file` windows up to `DefaultReadLines=2000` / `DefaultReadMaxBytes=48_000` in `agent/execenv/local_files.go`).
3. **Whole-file schema discovery cost.** Reading a 1,500-line file just to see its exported types, methods, and section layout consumes thousands of input tokens when a compact line-indexed outline suffices for targeting a later `read_file` window.

External prior-art retrieval experiments in `codegraff`'s `codedb` integration (`ADR 0019`, `ADR 0207`, outside this repository) established two empirical baselines relevant here: structural outlines plus lexical/caller composers cut round trips sharply on multi-file navigation, while plain lexical and structural signals outperformed Reciprocal Rank Fusion (RRF), adaptive graph weighting, and per-file cheap-LLM classifiers (`jevgrep`) in Mean Reciprocal Rank (MRR).

## Architecture options compared

| Dimension | Option A: In-process `execenv` extractor (Phase 1) | Option B: Managed local MCP server | Option C: Cold LSP or remote/LLM classifier (Rejected) |
| --- | --- | --- | --- |
| Execution locus | In-process inside `agent/execenv` | Child process via `agent/internal/mcp/manager.go` | Per-call `gopls`/`tsserver` spawn, or remote/cheap-LLM calls |
| Startup and tail latency | Sub-second bounded walk per call | 10s `connectOne` / `reconnectDialTimeout`, 30s `reconnectBackoff` | Multi-second monorepo cold LSP load (`ADR 0344`); O(N) HTTP latency |
| Sandbox confinement | Direct `sandboxFS`, `underMasked`, and `openBeneathRoot` | `WithSandboxWrapper` and `confineCommandUnderSandbox` | Egress risk for remote rerankers; cache/tmp friction under `bwrap` |
| Worktree live edits | Reads active `LocalExecutionEnvironment.RootDir` | Requires re-rooting or per-worktree daemon on `enterWorktree` | Stale LSP workspace or re-index on `WithWorkingDirectory` |
| Network egress | Zero egress | Zero when stdio local-only (`DenyNetworkException` safe) | Remote embedding/rerank violates local-only default |
| Structural fidelity | Exact Go AST (`go/ast`) plus lexical scan for TS/Swift/Python/Rust | Depends on external index binary (such as `codedb mcp .`) | Full compiler types (LSP) at prohibitive cold-start cost |

### Option A: In-process lexical and AST extractor (Recommended Phase 1)

Expose optional structural navigation backed by an in-process capability on `agent/execenv.LocalExecutionEnvironment`, parallel to `StructuredGrepExecutor`, `GlobBudgeter`, and `DirListBudgeter` (`agent/execenv/execenv.go`). For Go files, parse directly with Go standard library `go/ast` and `go/parser` (zero external binaries, zero CGo). For TypeScript/JavaScript, Swift, Python, and Rust, run a lightweight ctags-free line/brace/indentation scanner that extracts top-level declarations, signatures, receiver/class scopes, and line ranges. Traversal selects its filesystem layer through `e.sandbox()` (`agent/execenv/local_scratch.go`): confined environments (including `WriteBlocked` `ModeOff` delegates) route through `sandboxFS` base checks (`openReadBaseFd` / `openRead`), `secureDirFS` with `openBeneathRoot`, and descendant `underMasked` pruning; only unconfined environments (`e.sandbox() == nil`) walk via `boundedDirFS`. Both paths enforce chunked `GlobBudget` limits, single-walk `readIgnoreRules` `.gitignore` loading, and a pre-filter `<= 10,000` examined-entry visit cap (`agent/execenv/securepath_browse.go`, `agent/execenv/search_patterns.go`).

### Option B: Managed local MCP integration

Run a standalone local binary (such as `codedb mcp .`) through Evener's S19 MCP manager (`mcp.NewManager` in `agent/internal/mcp/manager.go`). This inherits `WithSandboxWrapper` (`confineCommandUnderSandbox`, scrubbed `cmd.Env`, private child-env fd delivery) and `run_code` partitioning (`partitionsMCPIntoRunCodeForDefs` in `agent/session_tool_definitions.go`). Two obstacles make Option B Phase 2 material at earliest:

1. **Worktree swap drift:** When `manage_worktree` calls `enterWorktree` or `exitWorktree` (`agent/session_worktree_state.go`), `s.env` swaps via `LocalExecutionEnvironment.WithWorkingDirectory`, while `s.mcpMgr` (`agent/session_init.go`) remains pinned to its startup root and `InfraReadRoots`. Keeping a warm MCP index aligned with active worktree swaps requires lifecycle re-anchoring or multi-root protocol plumbing.
2. **Operational footprint:** Shipping and supervising an external index binary across Linux and Darwin (`bwrap` and `sandbox-exec`), handling `RetryFailed` dial windows, and indexing untracked working-tree edits add failure modes before the retrieval gain is proven on Evener's evaluation suites.

Option B remains viable later when cross-repository warm indexes or full language parsers justify a resident process, provided a local-only policy guard (mirroring `codedb_local.zig`) enforces stdio-only, loop-free local execution without network egress.

### Option C: Cold one-shot LSP and remote/LLM classifiers (Rejected)

1. **Cold one-shot LSP (`gopls`, `tsserver`, `sourcekit-lsp`):** Spawning a language server per tool call incurs multi-second workspace loading and type-checking timeouts on large monorepos (`ADR 0344`) and writes language caches that collide with `CacheOverlay` / `CacheSessionPrivate` rules (`agent/sandbox/resolve.go`).
2. **Remote embedding/rerank and cheap-LLM `jevgrep`:** Remote vector or rerank services introduce network egress that fails under `--sandbox-net off` (`SandboxNet` in `agent/session_config.go`). Per-file cheap-LLM filtering (`jevgrep`) pays O(N) HTTP round trips and scored worse on MRR than plain lexical + outline retrieval in `codedb` benchmarks (`ADR 0207`).

## Phase 1 architecture and dataflow

```mermaid
flowchart TD
    Model[Model request with frozen req.Tools] --> Dispatch{Deferred tool or tool_search}
    Dispatch -->|tool_search / reactive disclosure| Schema[Full schema delivered in conversation tail]
    Dispatch -->|symbol_around / code_outline / callpath| Handler[agent tool handler via reg.Register]
    Handler --> Cap{Check e.sandbox}
    Cap -->|non-nil sandboxFS| BaseOpen[sandboxFS.openReadBaseFd or openRead + secureDirFS]
    Cap -->|nil unconfined| UnconfinedWalk[boundedDirFS over RootDir]
    BaseOpen --> MaskGate[underMasked prunes masked dirs and files before ignore read or descend]
    UnconfinedWalk --> Filter[Single walk: pre-filter 10k visit cap + readDirChunked + readIgnoreRules]
    MaskGate --> Filter
    Filter --> Read[openBeneathRoot or DirFS Open + readBounded]
    Read --> ParseGo[Go files: go/parser + go/ast]
    Read --> ParseLex[TS / Swift / Python / Rust: lexical block scanner]
    ParseGo --> Composer[One-shot composer: mark partial if visit cap hit]
    ParseLex --> Composer
    Composer --> Result[Bounded StructuredResult under registry limits]
```

## Tool surface and KV-cache discipline

### High-signal one-shot composers

Following the composer pattern (`ADR 0019`, `codedb_around.zig`), Phase 1 proposes three high-level read-only composer tools, leaving granular AST/type queries out of the model-facing surface:

| Tool / verb | Arguments | Single-round output |
| --- | --- | --- |
| `code_outline` (`outline <path>`) | `path` (file or package dir), optional `depth` | Hierarchical symbol table (kind, name, signature, `start-end` line span) |
| `symbol_around` (`around <symbol>`) | `symbol`, optional `path` scope, `max_callers` (default 15) | Defining declaration(s) with file and build constraint + line-numbered body excerpt + grouped caller sites (`file:line` + enclosing symbol + snippet) |
| `callpath` (`callpath <from> <to>`) | `from`, `to`, optional `path` scope, `max_depth` (default 4) | Shortest source-level call chains between `from` and `to` with defining `file:line` hops and build/platform constraints (scoped to examined files when partial) |

Each verb compresses a 2-to-4-turn search-and-read sequence into one bounded call while leaving full body edits anchored on exact line numbers for `read_file`, `edit_file`, or `apply_patch`. Platform-specific and build-constrained definitions stay distinct: `symbol_around` and `callpath` key symbols by defining file and record parsed `//go:build` headers or OS/arch filename suffixes (`_linux.go`, `_darwin.go`), reporting multi-target paths as source-level candidates whenever every hop's build constraint remains unverified for the active host. For example, `secureDirFS.Open` (`agent/execenv/securepath_browse_fdops_unix.go`, `linux || darwin`) calls `openBeneathRoot`, which resolves to `openat2Retry` on Linux (`agent/execenv/securepath_linux.go`) and reaches `walkComponents` strictly on Darwin (`agent/execenv/securepath_darwin.go`).

### Deferred surface and KV-cache preservation

Evener freezes `systemPromptFrozen` (`agent/session_prompts.go`) at launch and builds one immutable wire `req.Tools` slice via `rebuildToolDefsCache` (`agent/session_tool_definitions.go`). Adding verbose JSON schemas to `defaultPreloadedTools` inflates Turn-1 input tokens across every session, including prose, ops, and small-repo tasks that skip structural navigation.

To preserve the KV-cache prefix and zero Turn-1 prompt-prose bloat:

1. **Register as deferred built-in tools:** Exclude `code_outline`, `symbol_around`, and `callpath` from `defaultPreloadedTools` (`agent/session_tool_definitions.go`). Each emits only a bare `deferredToolStub` (name, empty description, open object schema) in `cachedToolDefs`, keeping full parameter schemas out of Turn 1.
2. **Discover via `tool_search` and `--preload-tool`:** Models load full schemas on demand via `execToolSearch` (`agent/session_tools_deferred.go`), which emits schema JSON into the tool-result tail while leaving `cachedToolDefs` byte-identical across turns. Workflows that rely heavily on structural navigation can opt in upfront via `SessionConfig.PreloadTools` (`agent/session_config.go`).
3. **Integrate cleanly with `run_code`:** Under `ToolModeCodeModeOnly` (`agent/session_tool_definitions.go`, `agent/session_tools_codemode.go`), structural tools join `tools.<name>` inside `run_code` via `isCodeModeOnlySurfaceLocked`, matching `grep`, `glob`, and `list_dir`.
4. **Keep `grep` and `shell` unobstructed:** Leave `grep` (`grep_search`), `glob`, and `shell` unconditionally available and unintercepted (avoiding `codedb_guard_scope.zig` blocking friction). Regex search and shell pipelines handle string literals, comments, templates, configuration files, and cross-language queries that structural symbol scanners omit.

## Sandbox, symlink, and worktree contracts (S13, S14)

Structural navigation reads user source trees and must obey Evener's S13 worktree and S14 sandbox invariants (`agent/sandbox/resolve.go`, `agent/execenv/securepath.go`):

1. **Root, symlink, and descendant-mask confinement:** Traversal checks `e.sandbox()` (`agent/execenv/local_scratch.go`), which returns non-nil whenever `ResolvedPolicy.FileToolConfined()` holds (every enforced mode plus write-blocked `ModeOff` delegates). Confined environments open base targets via `sandboxFS.openReadBaseFd` or `openRead` (`agent/execenv/securepath_fdops_unix.go`) and walk via `secureDirFS` (`agent/execenv/securepath_browse_fdops_unix.go`), opening every directory and source file via `openBeneathRoot` (`RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS` on Linux in `agent/execenv/securepath_linux.go`, component-wise `O_NOFOLLOW` on Darwin in `agent/execenv/securepath_darwin.go`). Unconfined environments where `e.sandbox()` returns nil walk via `boundedDirFS` (`agent/execenv/search_patterns.go`). Because `secureDirFS` enforces root containment and symlink refusal while leaving descendant mask checks to the walker, the structural walker applies `s.underMasked` (`ResolvedPolicy.Masks`) identically to `grepTreeWalk` (`agent/execenv/securepath_browse.go`): pruning masked directories (`fs.SkipDir`) before descending and skipping masked files before reading `.gitignore` rules or source bytes. Pseudo-filesystems (`pseudoFsRoots` in `agent/execenv/securepath_browse.go`) and symlink escapes fail closed or stay invisible.
2. **Work and byte bounds:** Directory listings reuse `GlobBudget` and `readDirChunked` (`agent/execenv/search_patterns.go`) for chunked directory reads, per-directory entry limits, live-entry ceilings, and `.gitignore` rule budgets. Because `GlobBudget.match()` counts only matched results up to `maxGlobMatches` (`10_000`), the structural walker adds an explicit pre-filter examined-entry visit counter capped at `<= 10,000` entries per call (charged before language/symbol filtering). Reaching the visit cap stops the scan cleanly, marks the response as partial/truncated, and scopes any `callpath` shortest-path claim strictly to the examined files. File reads use `readBounded` (`grepMaxFileBytes = 16 << 20`, cancellation-checked, stall-deadline armed via `armStreamDeadline`) and skip NUL-bearing binary files.
3. **Single-walk `.gitignore` and dotfile alignment:** The walker loads each admitted directory's `.gitignore` incrementally during its single visit-capped walk via `readIgnoreRules` and `e.ignoreMatcherCacheFor()` (`agent/execenv/gitignore.go`, backed by `ignoreMatchers` in `agent/execenv/local.go`), matching `grepTreeWalk.loadDirIgnores` (`agent/execenv/securepath_browse.go`) and avoiding the separate `fs.WalkDir` pass in `loadIgnoreSetCached`. Mask checks run on each `.gitignore` path before calling `readIgnoreRules`, and dotfile or ignored subtrees skip before charging downstream source reads.
4. **Live working-tree freshness across worktree swaps:** Uncommitted edits are parsed directly from the active filesystem on each call, avoiding stale background index snapshots. When `manage_worktree` switches lanes via `enterWorktree` or `exitWorktree` (`agent/session_worktree_state.go`), the updated `LocalExecutionEnvironment` (from `WithWorkingDirectory`) immediately anchors all `outline`, `around`, and `callpath` queries to the new worktree root. Any optional per-environment AST/symbol cache must key entries by full stat identity `(canonical_path, dev, ino, size, mtime_ns, ctime_ns)` on Linux and Darwin (falling back to `(canonical_path, size, mtime_ns)` only where those dimensions are absent) so rapid same-size, same-mtime edits or `mv` swaps invalidate cleanly.

## Evaluation gate before shipping

No structural tool or prompt mention enters `agent/` without passing the three-tier verification protocol in `docs/developing-evener/system-prompting.md` ("Testing and evaluating prompt changes"):

1. **Deterministic structural and confinement tests:** Verify `TestShippedPromptsOnlyNameToolsTheSessionHas` (`agent/bundled_prompt_tool_mentions_test.go`), `TestSystemPromptRendersForEveryConfiguration` and `TestSystemPromptRendersTheSessionData` (`agent/system_prompt_test.go`), and `TestOneShotOmitsCeremonyTools` (`agent/oneshot_ceremony_test.go`), plus `execenv` sandbox arm-parity tests covering `openBeneathRoot`, `Masks`, pre-filter visit caps and partial-result reporting, and live uncommitted edits.
2. **Zero-container prefix replay:** Replay recorded `.api.jsonl` Turn 1 through Turn 3 traces comparing baseline vs. deferred-stub `req.Tools` to verify zero Turn-1 overthinking or reasoning-token inflation.
3. **Paired AB/BA container benchmark and model checks:** Run wave-interleaved AB/BA trials with `--api-log on` across multiple model families and large Go, TypeScript, and Swift suites against identical base commits, plus weak-model schema microbenchmarks and `evener doctor` session-health audits. Promotion requires `>=` raw pass parity, zero reasoning-replay loss, and a net reduction in total normalized input tokens (uncached + cache read + cache write), output tokens (including reasoning tokens and peak single-round output), and tool-call round counts, excluding provider rate-limit/outage pairs from efficiency deltas while reporting all raw outcomes side by side.

## Implementation sizing estimate (Phase 1)

| Component | Estimated size (LOC) | Scope |
| --- | --- | --- |
| `agent/execenv` capability + Go/lexical extractors | ~350 to 500 LOC | `go/ast` parser, TS/Swift/Python/Rust scanner, `sandboxFS` + `underMasked` + visit-capped walk |
| `agent/internal/tool` + `agent/` deferred wiring | ~120 to 180 LOC | `DefCodeOutline`, `DefSymbolAround`, `DefCallpath`, `execenv` dispatch, `StructuredResult` |
| Unit, sandbox-parity, and fuzz tests | ~500 to 800 LOC | Arm-parity, symlink/mask refusal, visit-cap truncation, parser fuzzing |

## Known gaps (deferred to implementation)

Phase 1's lexical/AST design explicitly defers several language and dispatch edge cases:

1. **Dynamic dispatch and higher-order calls:** `callpath` and `symbol_around` trace static call expressions and named method receivers; interface dispatch, function values stored in structs/maps, reflection, and dependency-injection containers remain invisible without whole-program type-checking (such as `golang.org/x/tools/go/packages`).
2. **Aliased, dot, and re-exported imports:** Go dot/aliased imports, TypeScript barrel re-exports (`export * from`), and Swift `@_exported` modules can cause cross-file caller matching to under-report or over-match homonymous symbols.
3. **Generated files and macros:** `go generate` artifacts, protobuf outputs, Rust declarative/proc macros, TypeScript decorators, and Swift macros are indexed only in their post-expansion on-disk text form (subject to `.gitignore` skipping ignored build directories).
4. **Overloaded and shadowed names:** Same-named methods across unrelated Go structs, TypeScript classes, or Swift extensions are disambiguated heuristically when receiver types are absent in lexical mode; caller grouping must mark unverified homonym matches clearly so models verify via `read_file`.
5. **Cross-repository references under `ModeRestricted`:** Confined `ModeRestricted` sessions read only `FileTool.ReadRoots` (the active worktree plus scratch); external module caches (`GOMODCACHE`, `node_modules`) remain outside file-tool roots unless explicitly granted.
6. **Multiline strings and nested comments in lexical scans:** The non-Go line/brace/indentation scanner can mis-scope declarations inside multiline raw strings, template literals, heredocs, or nested block comments; callers fall back cleanly to `grep` and `read_file`.

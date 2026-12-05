# Native JS Code Mode and Unified RLM Runtime (Phase 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build and verify Phase 1 of Evener's native, capability-sandboxed JavaScript Code Mode and unified Depth-1 + Depth > 1 RLM runtime (`run_code`) across three independently shippable PRs (PR 1A, PR 1B, PR 1C).

**Architecture:** Run `modernc.org/quickjs@v0.27.0` inside a hidden single-binary subcommand (`evener _code-worker`, root module only so `agent/go.mod` stays free of `modernc.org/libc`) wrapped in a zero-FS, zero-net `bwrap`/Seatbelt sandbox over multiplexed `(worker_epoch, cell_gen)` stdio NDJSON-RPC pipes. Every external call crosses the session host bridge into Evener's existing authorities (`Registry.ExecuteCall` with arrival-ordered read/write barriers, `artifactstore` via shared `read_transcript` admission, zero-tool wire-checked `singlecall`, and canonical local-branch `agents.run`/`spawn` with generation-scoped `InlineOnly` inline waiters), backed by immutable generation-pinned `code_workspace/` checkpoints committed via `DoorSynced` and bounded `schema.Turn.CodeCalls` evidence.

**Tech Stack:** Go 1.27 (`CGO_ENABLED=0`, `linux/amd64` and `darwin/arm64`), `modernc.org/quickjs@v0.27.0` (`modernc.org/libc v1.79.0`), `github.com/santhosh-tekuri/jsonschema/v5`, Linux `bwrap`, macOS Seatbelt (`sandbox-exec`), Evener `agent` / `llm` / `appwire` / `apptranscript` / `transcriptindex` / `atif` modules.

**Spec:** `docs/superpowers/specs/2026-11-28-code-mode-rlm-design.md`

## Global Constraints

- Single static binary `CGO_ENABLED=0` for `linux/amd64` and `darwin/arm64` (`.goreleaser.yml`); `GOOS=windows` must stay compile-clean using platform-suffixed seam files (`_unix.go`/`_other.go`), never blanket `//go:build darwin || linux` on exported packages (`docs/developing-evener/conventions/go-workspace.md`).
- `modernc.org/quickjs@v0.27.0` lives strictly in the root module (`go.mod`, `internal/codeworker`, `cmd/evener`); `agent/go.mod` must not add `modernc.org/quickjs` or `modernc.org/libc`. Verify module hygiene with `scripts/gate/go-module-consumer-check.sh` after any `go.mod` edit.
- Zero edits to `agent/prompts/system.md.tmpl`. All new skill copy (`internal/bundled/skills/using-code-mode/SKILL.md`) uses original Evener collaborator prose (`docs/developing-evener/system-prompting.md`), `< 400` tokens, with a frontmatter `description` stating strictly when to read the skill.
- Zero copy or phrasing assertions in any test (`docs/developing-evener/testing.md`): assert structured fields, typed errors, exit codes, and side effects only.
- `schema.Turn` fields MUST stay in strict alphabetical JSON-key declaration order (`agent/schema/turn.go:441-450`); both `transcript.DecodeEntry` and `delegatestore` enforce `DisallowUnknownFields()`.
- QuickJS bindings returning `NewPromiseCapability().Promise` MUST use `VM.RegisterFunc(..., func(...) quickjs.Value)` (never `RegisterHostFunc`, which turns `quickjs.Value` into `{}`); set `globalThis.__cellSettled = true` in both `try { ... } finally` AND outer `.then/.catch`; format JS errors as `String(e) + "\n" + String(e.stack).slice(0, 4096)`; call `VM.SetMaxStackSize(0)` (slots, never `1 << 20`).
- Per-module test runs plus `make lint-evenerfuzz` before finalizing any PR touching `agent`. Never run `make lint`, `make vet`, and `make test-web` concurrently on this host.
- Branch PR 1A and PR 1B directly from `origin/main` in isolated worktrees. Branch PR 1C from `origin/main` after PR 1A, PR 1B, PR `#7908`, and PR `#7910` merge.

## Review Focus

Five implied edge-case failure modes pinned explicitly by task tests below:
1. **Cross-cell `const`/`let` redeclaration and destructuring** (`const x = 1` in cell 1, `const x = 2` and `const { a, b } = obj` in cell 2) must persist and update workspace bindings cleanly without `SyntaxError: Identifier 'x' has already been declared` (pinned in Task 6).
2. **Early rejection in `Promise.all` with a slow sibling host call** (fast call rejects while a slow `tools.run_shell_command` or `agents.run` sibling is in flight) must cancel and join the slow sibling before returning, leaving zero leaked goroutines or orphan child delegates (pinned in Task 11 and Task 12).
3. **Multi-cell batch with mid-batch worker loss and later sibling cancellation** (`cell 1 succeeds -> cell 2 times out/kills worker -> cell 3 reads cell 1's variable -> sibling call 4 cancels`) must rehydrate cell 3 from the round-local staged head and persist cell 1 and cell 3's generations and sub-LM usage through `appendCanceledToolResults` (pinned in Task 8).
4. **Hub-only Manager and `explorer` role under `CodeModeOnly`** must refuse local `agents.run` on a hub-only Manager identically to direct `delegate`, and must resolve `explorer` (lacking `run_code`) to `direct` rather than stranding its read tools (pinned in Task 12 and Task 13).
5. **Untrusted `$ref: "file:///etc/passwd"` vs large valid OpenAPI MCP schemas** must fail closed across `singlecall`, `agents.run`, `tools.delegate`, `llm.Generate`, and `registry.Register` without touching host files, while a valid 96 KiB / depth-20 MCP schema still registers cleanly in `registry.Register` (pinned in Task 1).

---

## File Map (Three-PR Decomposition)

### Part 1: PR 1A (`origin/main`, ~450–550 prod LOC)
- `llm/closed_schema.go` + `llm/closed_schema_test.go` — shared closed `jsonschema/v5` compiler (`NewClosedSchemaCompiler`, `CompileUntrustedJSONSchema`, `CompileRegistryJSONSchema`).
- `llm/generate.go`, `agent/jobs.go`, `agent/internal/tool/registry.go` — wire all existing `jsonschema.NewCompiler()` call sites through `llm`'s closed compiler.
- `llm/types.go`, `llm/providers/responses/input.go`, `llm/providers/chatcompletions/request.go`, `llm/providers/internal/protocolhttp/call.go` — `ResponseFormat.NegotiateStrict`, `json_object` fallback schema instruction, and final wire-body zero-tool assertion (`ForbidTools` on `protocolhttp.Call` / `llm.Request.RequireNoTools`).
- `agent/internal/singlecall/caller.go` + `agent/internal/singlecall/caller_test.go`, `agent/session_singlecall.go` — routed zero-tool single-shot LLM API with detached `APIAttemptGroup`, `AddUsage` (including failed schema validation), and `jsonschema/v5` validation.
- `agent/internal/tool/registry.go`, `agent/internal/mcp/manager.go`, `agent/session_tools_file.go`, `agent/session_tools_shell.go` — `ExecResult.{StructuredValue, ImageSourcePath, PrivateEvidence}`, `StructuredResult`, MCP `StructuredContent`, and structured results for `glob`, `grep`, `list_dir`, `read_file`.

### Part 2: PR 1B (`origin/main`, ~500–650 prod LOC)
- `agent/sandbox/code_worker.go`, `agent/sandbox/code_worker_seatbelt.go`, `agent/sandbox/code_worker_test.go` — zero-FS/zero-net `CodeWorkerPolicy` (`bwrap` with dynamic dev-build ELF check + trimmed Seatbelt with `defineRead` `-D` params).
- `agent/execenv/execenv.go`, `agent/execenv/local_pipe.go`, `agent/execenv/local_pipe_unix.go`, `agent/execenv/local_pipe_other.go` — `PipeArgvExecutor` and `PipeHandle`.
- `go.mod`, `go.sum`, `agent/codemodewire/protocol.go`, `internal/codeworker/{compiler.go,clone.go,worker.go,worker_test.go}`, `cmd/evener/main.go` — shared wire protocol package (exported from `agent` so root-module `internal/codeworker` and `agent/internal/codemode` share one frame schema without violating Go `internal/` visibility or leaking `quickjs` into `agent/go.mod`) and `_code-worker` hidden subcommand running `modernc.org/quickjs@v0.27.0` with `RegisterFunc` Promises, dual settlement fence, top-level declaration promotion, structured-clone serializer, and bounded stack formatting.
- `agent/internal/codemode/{pool.go,rss_linux.go,rss_darwin.go,rss_other.go,pool_test.go}`, `agent/session_close.go` — root-tree `codeWorkerPool` with VM-suspension CPU permits, idle/LRU eviction, subtree RSS watchdog, and close in both `closeTerminal` and `releaseForRetirement`.
- `agent/internal/codemode/{workspace.go,blobs_unix.go,blobs_other.go,workspace_test.go}`, `agent/session_tools.go`, `agent/fork.go`, `agent/delegate_fork_context.go`, `cmd/evener/serve_wiring.go` — immutable generation-pinned `code_workspace/`, daemon-hashed confined blobs, `.gc.lock`, round-local staged head, unified `DoorSynced` commit across `appendToolResults` and `appendCanceledToolResults`, common `writeForkChildWithConfig` copy (`ForkSession`/`ForkSessionAtUserTurn`/`AsideSession`), `delegate(fork_context: true)` copy, and `thread/clear` config carry + predecessor preservation.

### Part 3: PR 1C (`origin/main` after PR 1A, 1B, `#7908`, `#7910`, ~550–750 prod LOC)
- `agent/schema/turn.go`, `agent/schema/config_snapshot.go`, `agent/session_config.go`, `agent/internal/atif/atif.go`, `agent/eval.go`, `internal/apptranscript/`, `internal/transcriptindex/`, `agent/doctor/transcript.go` — `Turn.CodeCalls` (alphabetical order, `<= 64 KiB`), `ConfigSnapshot` code-mode fields, and usage/evidence projections.
- `agent/session_codemode_nested.go`, `agent/session_tools.go`, `agent/session_tools_delegate.go`, `agent/session_goal.go`, `agent/session_escalation.go`, `agent/events/payloads.go`, `appwire/types_thread.go`, `cmd/evener/serve.go` — `Session.execNestedTool`, arrival-ordered read/write barriers, `manage_worktree` full barrier, exact pre/post hook semantics, `PostToolBatch`, goal progress, `ctxOuterToolCallID` for `delegate_send`, conservative job settlement, pauseable serialized escalation, and 1-image forwarding.
- `agent/internal/codemode/{bridge.go,budget.go,catalog.go,bootstrap.js}`, `agent/session_tools_codemode.go`, `agent/tool_web_fetch.go`, `agent/internal/contextmgr/summarize_route.go` — `run_code` tool, host bridge (`tools.*`, `artifacts.*` via shared `read_transcript` admission, `llm.query`/`llm.map`, JS helpers), tree-wide `RootCodeBudget`, and `TurnToolResults.Usage` rollup.
- `agent/delegate_inline.go`, `agent/delegate_delivery.go`, `agent/delegate_tree_stop.go`, `agent/session_tools_communicate.go`, `agent/session_tools_hub.go`, `agent/session_tools_jobs.go`, `agent/subagents.go`, `internal/bundled/agents/{subagent.md,code_explorer.md}` — canonical local-branch `agents.run`/`spawn`, generation-scoped `InlineOnly`, executor-level `PacketUpdate` suppression, partitioned commit-abort-before-compare-and-stop teardown, `ClaimIdleRuntimeRelease` before safe worktree disposal, default `"default"` role, `opts.tools` narrowing.
- `agent/session_tool_definitions.go`, `agent/session_prompts.go`, `agent/session_tool_round.go`, `agent/session_compaction.go`, `agent/transcript_read.go`, `agent/session_guide_disclosures.go`, `internal/bundled/skills/using-code-mode/SKILL.md`, `cmd/evener/{launch_flags.go,run.go,serve.go}`, `docs/product/subsystems.md` — `ToolMode`, post-ceiling child resolution, threaded prepared-request admission, outer `WebSearch` suppression, `buildPromptData` consistency, compaction `workspace_gen_id` + raw-transcript restore, CLI flags, bundled skill, and evergreen docs.
- `internal/codeworker/bwrap_security_test.go`, `agent/codemode_integration_test.go`, `agent/codemode_agents_test.go` — end-to-end real-sandbox security, parity, and concurrency verification suite.

---

# Part 1: PR 1A — Closed Schemas, Routed `singlecall`, and Structured Tool Returns

> Branch from `origin/main` in a dedicated worktree (`manage_worktree create`).

### Task 1: Universal Closed `jsonschema/v5` Compiler and Scoped Untrusted Bounds

**Files:**
- Create: `llm/closed_schema.go`
- Create: `llm/closed_schema_test.go`
- Modify: `llm/generate.go:437-450`
- Modify: `agent/jobs.go:1924-1945`
- Modify: `agent/internal/tool/registry.go:1330-1350`

**Interfaces:**
- Consumes: `github.com/santhosh-tekuri/jsonschema/v5` (`Compiler`, `Draft2020`, `Schema`).
- Produces:
  - `llm.NewClosedSchemaCompiler() *jsonschema.Compiler` — compiler with `Draft = jsonschema.Draft2020` and `LoadURL` returning an error for every external URL scheme (including `file://`, `http://`, `https://`).
  - `llm.CompileUntrustedJSONSchema(uri string, raw []byte) (*jsonschema.Schema, error)` — enforces `len(raw) <= 64*1024` and JSON nesting depth `<= 16`, then compiles via `NewClosedSchemaCompiler()`.
  - `llm.CompileRegistryJSONSchema(uri string, raw []byte) (*jsonschema.Schema, error)` — enforces a generous `2*1024*1024` byte cap (matching `tool.MaxToolArgumentBytes`) with no 16-level depth cap, then compiles via `NewClosedSchemaCompiler()`.

- [ ] **Step 1: Write failing tests in `llm/closed_schema_test.go` and `agent/jobs_schema_closed_test.go`**

```go
// llm/closed_schema_test.go
func TestCompileUntrustedJSONSchema_RejectsExternalFileRef(t *testing.T) {
	// Must fail closed without invoking os.Open on a real temp file created in t.TempDir().
	secret := filepath.Join(t.TempDir(), "secret.json")
	_ = os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600)
	raw := []byte(fmt.Sprintf(`{"$ref":"file://%s"}`, secret))
	if _, err := llm.CompileUntrustedJSONSchema("urn:test:untrusted", raw); err == nil {
		t.Fatal("expected external file:// $ref to be rejected")
	}
}

func TestCompileUntrustedJSONSchema_EnforcesSizeAndDepthCaps(t *testing.T) {
	// Verify > 64 KiB rejected, depth > 16 rejected, valid local #/$defs ref accepted.
}

func TestCompileRegistryJSONSchema_AllowsLargeDeepMCPSchemaAndRejectsFileRef(t *testing.T) {
	// Verify a valid 96 KiB, depth-20 nested object schema compiles cleanly,
	// while a file:// $ref is still rejected.
}
```

Also add a test verifying `llm.Generate` (`compileSchemaUnlocked`) and `validateStructuredResult` (`agent/jobs.go:1924`) reject `{"$ref": "file://<tmpfile>"}`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./llm -run 'TestCompile(Untrusted|Registry)JSONSchema' -count=1`  
Expected: FAIL (undefined symbols `CompileUntrustedJSONSchema` / `CompileRegistryJSONSchema`).

- [ ] **Step 3: Implement `llm/closed_schema.go` and wire all 3 compiler call sites**

- In `llm/closed_schema.go`: implement `NewClosedSchemaCompiler`, `CompileUntrustedJSONSchema` (`MaxUntrustedSchemaBytes = 64 << 10`, `MaxUntrustedSchemaDepth = 16`), and `CompileRegistryJSONSchema` (`MaxRegistrySchemaBytes = 2 << 20`). Implement iterative depth measurement over `json.NewDecoder` tokens (no unbounded recursion).
- In `llm/generate.go:437-450`: replace `jsonschema.NewCompiler()` in `compileSchemaUnlocked` with `NewClosedSchemaCompiler()`.
- In `agent/jobs.go:1924-1945`: replace `jsonschema.NewCompiler()` in `validateStructuredResultWithAddResource` with `llm.NewClosedSchemaCompiler()` plus untrusted size/depth check.
- In `agent/internal/tool/registry.go:1330-1350`: replace `jsonschema.NewCompiler()` in `compileSchemaWith` with `llm.NewClosedSchemaCompiler()` + `MaxRegistrySchemaBytes` guard (no depth-16 cap so valid MCP servers never trip `failRegister`).

- [ ] **Step 4: Run tests across `llm` and `agent`**

Run: `go test ./llm -run 'TestCompile|TestGenerate' -count=1 && go test ./agent/internal/tool/... -count=1 && go test ./agent -run 'TestValidateStructuredResult|TestDelegate' -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add llm/closed_schema.go llm/closed_schema_test.go llm/generate.go agent/jobs.go agent/internal/tool/registry.go
git commit -m "fix(llm,agent): enforce closed jsonschema URL loader across all dynamic compilers"
```

---

### Task 2: Provider-Adapter `ResponseFormat` Strictness Negotiation, `json_object` Fallback, and Final Wire-Body Zero-Tool Enforcement

**Files:**
- Modify: `llm/types.go` (`ResponseFormat`, `Request.RequireNoTools`)
- Modify: `llm/providers/responses/input.go:13-34`
- Modify: `llm/providers/chatcompletions/request.go:110-130`
- Modify: `llm/providers/internal/protocolhttp/call.go:65-115`
- Modify: `llm/providers/anthropic/protocol_request.go`, `llm/providers/google/request.go`, `llm/providers/responses/request.go`, `llm/providers/chatcompletions/request.go` (pass `ForbidTools: req.RequireNoTools` onto `protocolhttp.Call`)
- Test: `llm/providers/responses/response_format_test.go`, `llm/providers/chatcompletions/request_test.go`, `llm/providers/internal/protocolhttp/call_test.go`

**Interfaces:**
- Consumes: `openaichat.StrictExpressible`, `openaichat.StrictifyJSONSchema` (already in `llm/providers/internal/openaichat`).
- Produces:
  - `llm.ResponseFormat.NegotiateStrict bool` — when `true` and `Type == "json_schema"`, OpenAI Responses and Chat Completions adapters compute `openaichat.StrictExpressible(JSONSchema)`: emit `strict: true` with `StrictifyJSONSchema` copy when expressible, else `strict: false` with original schema (preventing HTTP 400 on optional fields); routes lacking native `json_schema` that downgrade to `json_object` append a bounded schema-instruction block to the system message for object-root schemas, or return a typed `ConfigurationError` before dispatch for non-object roots.
  - `llm.Request.RequireNoTools bool` — propagated to `protocolhttp.Call.ForbidTools bool`; after `registry.Prune` AND `registry.ApplyBodyConstants` (`protocolhttp/call.go:73-75`), `Prepare` rejects the request before HTTP send if the final wire body contains non-empty `tools`, `tool_choice`, `tool_config`, or native search fields (`web_search_options`, `google_search`).

- [ ] **Step 1: Write failing tests**

- In `llm/providers/responses`: test `toResponsesResponseFormat` with `NegotiateStrict: true` on (a) strict-expressible schema -> `strict: true` + `additionalProperties: false` injected via `StrictifyJSONSchema`; (b) schema with optional property not in `required` -> `strict: false` (never `strict: true` with invalid strict schema); (c) `structured == false` object-root -> `json_object` + schema instruction injected into instructions; (d) `structured == false` array-root -> error before dispatch.
- In `llm/providers/chatcompletions`: identical strict-negotiation + `json_object` fallback assertions.
- In `llm/providers/internal/protocolhttp/call_test.go`: test `Call{ForbidTools: true}` with a `Transport.Body` constant injecting `"tools": [{"type":"web_search"}]` -> `Prepare` returns non-nil error before sending.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./llm/providers/responses ./llm/providers/chatcompletions ./llm/providers/internal/protocolhttp -count=1`  
Expected: FAIL (missing `NegotiateStrict` / `ForbidTools` fields).

- [ ] **Step 3: Implement `NegotiateStrict`, `json_object` fallback prompt injection, and `ForbidTools` wire-body check**

- Add `NegotiateStrict bool` to `llm.ResponseFormat` and `RequireNoTools bool` to `llm.Request` in `llm/types.go`.
- Update `toResponsesResponseFormat` and `chatcompletions` request builder to negotiate strictness via `openaichat.StrictExpressible`/`StrictifyJSONSchema` when `NegotiateStrict` is true, and inject a bounded schema system instruction (capped at `16 KiB`) on `json_object` object-root downgrades (failing cleanly on non-object roots).
- Add `ForbidTools bool` to `protocolhttp.Call`, wire `req.RequireNoTools` in all 4 provider adapters, and inspect `c.Body` immediately after `registry.ApplyBodyConstants` in `protocolhttp.Prepare`.

- [ ] **Step 4: Run provider test suite**

Run: `go test ./llm/... -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add llm/types.go llm/providers/
git commit -m "feat(llm): add adapter ResponseFormat strict negotiation and final wire-body zero-tool guard"
```

---

### Task 3: Clean Routed Zero-Tool `singlecall` Completion Engine

**Files:**
- Create: `agent/internal/singlecall/caller.go`
- Create: `agent/internal/singlecall/caller_test.go`
- Create: `agent/session_singlecall.go`

**Interfaces:**
- Consumes: `llm.Client`, `llm.CompileUntrustedJSONSchema` (Task 1), `llm.Request.RequireNoTools` and `ResponseFormat.NegotiateStrict` (Task 2), `Session.resolveProfileForRef` / `resolveModelSwitchTarget` (`agent/subagent_model_selection.go`), `llm.NewAPIAttemptGroup` / `llm.WithAPIAttemptGroup` (`llm/api_attempt.go`).
- Produces:
  - `type singlecall.Request struct { Prompt, System, Model, ReasoningEffort string; Schema map[string]any; MaxTokens int; QueryID, CellID, ParentCallID string }`
  - `type singlecall.Result struct { Text string; Data any; RequestedRoute, ActualRoute, AttemptGroupID string; Usage llm.Usage; DurationMS int64; Err error }`
  - `func (c *singlecall.Caller) Query(ctx context.Context, req singlecall.Request) singlecall.Result`
  - `func (s *Session) CompleteSingleShot(ctx context.Context, req singlecall.Request) singlecall.Result`
  - Model resolution order: `""` or `"session"` -> `s.cfg.CodeLLMModel` if non-empty else active session profile; `"fast"` -> `profile.CheapModelRef()` with session-model fallback on provider refusal; explicit `"provider/model"` or bare `"model"` -> `s.resolveProfileForRef` + `resolveModelSwitchTarget`.
  - Always detaches any inherited `APIAttemptGroup` by installing a fresh `llm.NewAPIAttemptGroup` on `ctx`, builds `llm.Request` from an explicit allowlist (`Tools: nil`, `ToolChoice: nil`, `WebSearch: false`, `RequireNoTools: true`, `MaxTokens` clamped to `<= 16_384` and route max output), tolerates a single leading/trailing markdown JSON fence before local `CompileUntrustedJSONSchema` validation, ALWAYS calls `s.contextMgr.AddUsage(resp.Usage)` even when local schema validation fails, and NEVER calls `s.contextMgr.RecordInputTokensFor`.

- [ ] **Step 1: Write failing tests in `agent/internal/singlecall/caller_test.go`**

Test cases (using scripted `llm.Client` adapter):
1. Default route uses active session model (not cheap model); `CodeLLMModel` overrides default; `"fast"` routes to `CheapModelRef()` and falls back to session model on refusal; explicit `"provider/model"` resolves cross-provider.
2. Outbound `llm.Request` on a profile with `WebSearch` enabled carries `Tools == nil`, `ToolChoice == nil`, `WebSearch == false`, `RequireNoTools == true`, and zero session history.
3. Fresh detached `APIAttemptGroup`: calling `Query` inside a context that already has a parent `APIAttemptGroup` creates a distinct `AttemptGroupID` for each concurrent query.
4. Schema validation: valid fenced JSON ```` ```json\n{"ok":true}\n``` ```` parses and validates into `Result.Data`; invalid JSON returns typed `SchemaValidationError` AND still reports non-zero `Result.Usage` so caller records billed tokens; `{"$ref":"file:///etc/passwd"}` fails before any provider call.
5. `Session.CompleteSingleShot` calls `s.contextMgr.AddUsage` and leaves `RecordInputTokensFor` / compaction pressure untouched.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/internal/singlecall/... -count=1`  
Expected: FAIL (package does not exist).

- [ ] **Step 3: Implement `agent/internal/singlecall/caller.go` and `agent/session_singlecall.go`**

Follow the exact routing, detached attempt-group, allowlist request builder, markdown-fence stripping, and usage-accounting contracts above.

- [ ] **Step 4: Run tests**

Run: `go test ./agent/internal/singlecall/... -count=1 && go test ./agent -run 'TestCompleteSingleShot' -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/internal/singlecall/ agent/session_singlecall.go
git commit -m "feat(agent): add zero-tool routed singlecall completion engine"
```

---

### Task 4: `ExecResult.StructuredValue`, `ImageSourcePath`, `PrivateEvidence`, MCP `StructuredContent`, and Core Read Builtins

**Files:**
- Modify: `agent/internal/tool/registry.go:342-466, 956-1022`
- Modify: `agent/internal/mcp/manager.go:533-595, 1062-1085`
- Modify: `agent/session_tools_file.go:49-81`
- Modify: `agent/session_tools_shell.go:220-315`
- Test: `agent/internal/tool/registry_structured_test.go`, `agent/internal/mcp/manager_structured_test.go`

**Interfaces:**
- Produces:
  - On `tool.ExecResult`:
    - `StructuredValue any` (`json:"-"`)
    - `ImageSourcePath string` (`json:"-"`)
    - `PrivateEvidence bool` (`json:"-"`)
    - `BreakerHint string` (`json:"-"`) — populated when non-parking repetition advice appends to `Output`.
  - `type tool.StructuredResult struct { Output string; Value any; IsError bool; PrivateEvidence bool }` — unpacked in `dispatchedResult` so direct calls keep byte-identical `Output` while code mode reads `ExecResult.StructuredValue`.
  - `tool.RegisteredTool.CodeForbidden bool` and `tool.RegisteredTool.ReplayPolicy tool.ReplayPolicy` (`ReplaySafe`, `ReplayIdempotent`, `ReplayNever`).
  - MCP tools return `tool.StructuredResult` preserving `CallToolResult.StructuredContent` alongside `mcpResultToString(result)` (and on `result.IsError`, carrying `StructuredContent` on the error `ExecResult`!).
  - Builtins: `glob` -> `map[string]any{"paths": paths, "truncated": bool}`, `grep` -> `map[string]any{"matches": []GrepMatch, "truncated": bool}`, `list_dir` -> `map[string]any{"entries": entries, "truncated": bool}`, `read_file` -> `map[string]any{"path": path, "content": result, "offset": offset, "truncated": bool}` (and sets `ImageSourcePath = path` on `ImageResult`!).

- [ ] **Step 1: Write failing tests**

- `TestDispatchedResult_StructuredResultPreservesTextAndValue`: verifies direct `res.Output` is unchanged, `res.StructuredValue` carries native Go map/slice, `res.IsError` preserves `StructuredValue` (for MCP tool-level errors), and repetition breaker sets `res.BreakerHint`.
- `TestMCPManager_PreservesStructuredContentOnSuccessAndToolError`: verifies `CallToolResult{StructuredContent: map[string]any{"rows": 3}}` lands on `ExecResult.StructuredValue` in both `IsError: false` and `IsError: true`.
- `TestBuiltinReadTools_PopulateStructuredValueAndImageSourcePath`: verifies `glob`, `grep`, `list_dir`, `read_file` (text + PNG image setting `ImageSourcePath`).

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/internal/tool ./agent/internal/mcp -run 'TestDispatchedResult_Structured|TestMCPManager_PreservesStructured' -count=1`  
Expected: FAIL (missing `StructuredResult` / `StructuredValue`).

- [ ] **Step 3: Implement `StructuredResult`, `ExecResult` fields, MCP `StructuredContent`, and builtin read structured values**

Ensure existing direct-call output strings remain byte-identical so zero existing tests change behavior.

- [ ] **Step 4: Run PR 1A full verification gate**

Run: `go test ./llm/... ./agent/internal/tool/... ./agent/internal/mcp/... -count=1 && go test ./agent -run 'TestBuiltinReadTools|TestCompleteSingleShot|TestValidateStructured' -count=1 && make lint-evenerfuzz`  
Expected: PASS.

- [ ] **Step 5: Commit (PR 1A ready)**

```bash
git add agent/internal/tool/ agent/internal/mcp/ agent/session_tools_file.go agent/session_tools_shell.go
git commit -m "feat(tool,mcp): carry StructuredValue, ImageSourcePath, and MCP StructuredContent on ExecResult"
```

---

# Part 2: PR 1B — Sandboxed `_code-worker`, Pool, and Generation-Pinned `code_workspace/`

> Branch directly from `origin/main` in a dedicated worktree (zero dependency on PR 1A, `#7908`, or `#7910`).

### Task 5: `sandbox.CodeWorkerPolicy` (`bwrap` + Trimmed Seatbelt) and `execenv.PipeArgvExecutor`

**Files:**
- Create: `agent/sandbox/code_worker.go`
- Create: `agent/sandbox/code_worker_seatbelt.go`
- Create: `agent/sandbox/code_worker_test.go`
- Modify: `agent/execenv/execenv.go:127-145`
- Create: `agent/execenv/local_pipe.go`
- Create: `agent/execenv/local_pipe_unix.go`
- Create: `agent/execenv/local_pipe_other.go`
- Create: `agent/execenv/local_pipe_test.go`

**Interfaces:**
- Consumes: `sandbox.HostFacts`, `sandbox.paramSet.defineRead` (`agent/sandbox/seatbelt.go:193-201`), `seatbelt_base.sbpl` sysctl floor.
- Produces:
  - `type sandbox.CodeWorkerWrapper struct` with `func sandbox.NewCodeWorkerWrapper(facts sandbox.HostFacts, exePath string) (*sandbox.CodeWorkerWrapper, error)` and `func (w *CodeWorkerWrapper) Wrap(argv []string) (name string, args []string, err error)`.
    - Linux `bwrap`: `--unshare-user --unshare-pid --unshare-net --die-with-parent --new-session --tmpfs / --dev /dev --proc /proc --ro-bind <resolvedExe> /evener` + ELF `PT_INTERP` check binding minimal read-only `/lib`, `/lib64`, `/usr/lib` ONLY for dynamically linked dev/test binaries.
    - macOS Seatbelt: `(version 1) (deny default)` + `process-exec` + sysctl floor from `seatbelt_base.sbpl:59-100` + `/dev/null`/`/dev/zero`/`/dev/random`/`/dev/urandom` + `file-map-executable` + `/usr/lib`, `/System/Library`, dyld shared cache, `/private/var/db/timezone` + `<resolvedExe>` via `defineRead` `-D` params (zero network, zero `/Users`, zero `process-fork`).
    - Returns `(nil, nil)` when `facts` reports no enforcing OS sandbox backend (host parity fallback).
  - `type execenv.PipeHandle struct { Stdin io.WriteCloser; Stdout io.ReadCloser; Stderr io.ReadCloser; PID int; Wait func() (int, error); Kill func() }`
  - `type execenv.PipeArgvExecutor interface { SpawnPipeArgv(ctx context.Context, name string, args []string, env []string) (*PipeHandle, error) }` — sets `cmd.Env` to the exact supplied allowlist slice (never inherits host env), uses `Setpgid: true` on Unix, and kills `-PID` (`SIGKILL`) in `Kill()`.

- [ ] **Step 1: Write failing tests in `agent/sandbox/code_worker_test.go` and `agent/execenv/local_pipe_test.go`**

- Test Linux `CodeWorkerWrapper.Wrap` argv for static binary (contains `--unshare-net`, `--tmpfs /`, `--ro-bind <exe> /evener`, omits `/lib`) vs dynamic ELF binary (adds `/lib`, `/lib64`, `/usr/lib`).
- Test macOS Seatbelt SBPL generation: contains `(deny default)`, `process-exec`, `file-map-executable`, `sysctl-read`, `/private/var/db/timezone`, zero `network-outbound`, zero `process-fork`, and symlinked binary emits both `EXE` and `EXE_LINK` `-D` params without SBPL string interpolation.
- Test `LocalExecutionEnvironment.SpawnPipeArgv`: verifies empty allowlist env strips `ANTHROPIC_API_KEY` / host secrets, stdin/stdout echo works, and `Kill()` terminates the entire process group.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/sandbox -run 'TestCodeWorker' -count=1 && go test ./agent/execenv -run 'TestSpawnPipeArgv' -count=1`  
Expected: FAIL (undefined symbols).

- [ ] **Step 3: Implement `CodeWorkerWrapper` and `PipeArgvExecutor`**

Use `debug/elf` to detect `PT_INTERP` cleanly in pure Go (`CGO_ENABLED=0` safe across all GOOS). Keep `Setpgid`/`syscall.Kill(-pid, SIGKILL)` behind `local_pipe_unix.go` / `local_pipe_other.go` so `GOOS=windows` compiles cleanly.

- [ ] **Step 4: Run tests and cross-vet**

Run: `go test ./agent/sandbox -run 'TestCodeWorker' -count=1 && go test ./agent/execenv -run 'TestSpawnPipeArgv' -count=1 && GOOS=windows go vet ./agent/sandbox ./agent/execenv`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/sandbox/code_worker*.go agent/execenv/execenv.go agent/execenv/local_pipe*.go
git commit -m "feat(sandbox,execenv): add zero-FS/zero-net CodeWorkerPolicy and PipeArgvExecutor"
```

---

### Task 6: `internal/codeworker` (`modernc.org/quickjs@v0.27.0`), Structured-Clone Codec, and `cmd/evener _code-worker`

**Files:**
- Modify: `go.mod`, `go.sum` (root module ONLY: add `modernc.org/quickjs v0.27.0`, bump `modernc.org/libc v1.79.0`, `modernc.org/libquickjs v0.14.0`, `modernc.org/memory v1.12.1`, `modernc.org/fileutil v1.4.0`)
- Create: `agent/codemodewire/protocol.go` (shared wire frame types imported legally by both `agent/internal/codemode` and root-module `internal/codeworker`)
- Create: `internal/codeworker/compiler.go` (top-level `const`/`let`/`var`/`function`/`class` & destructuring workspace promotion + dual `finally`/`.then` settlement wrapper + QuickJS error/stack formatter)
- Create: `internal/codeworker/clone.go` (`schema_version: 1` structured-clone codec in JS bootstrap + host blob-spill chunking for values `> 256 KiB`, `max_checkpoint_graph_bytes = 2 MiB`, `max_checkpoint_nodes = 100_000`)
- Create: `internal/codeworker/worker.go` (`Run(in io.Reader, out io.Writer, buildID string) error`)
- Create: `internal/codeworker/worker_test.go`
- Modify: `cmd/evener/main.go:140-150` (early `_code-worker` dispatch before user config/hub init)

**Interfaces:**
- Consumes: `modernc.org/quickjs@v0.27.0`, `buildinfo.VersionLong()`, `agent/codemodewire.Frame` types.
- Produces:
  - Wire frames in `agent/codemodewire/protocol.go`: `Frame` tagged with `WorkerEpoch uint64`, `CellGen uint64`, `ReqID string`, `Type` (`init`, `ready`, `eval_cell`, `host_call`, `host_response`, `cell_output`, `blob_chunk`, `cancel_cell`, `reset_workspace`, `cell_done`, `shutdown`), `ProtocolVersion = 1`.
  - `internal/codeworker.Run(in io.Reader, out io.Writer, buildID string) error`:
    - `VM.SetMemoryLimit(256 << 20)`, `VM.SetMaxStackSize(0)`, zero `qjs:os`/`qjs:std` modules.
    - Mandatory `init` handshake verifying `(BuildID, ProtocolVersion)` and restoring structured-clone workspace + streamed blobs.
    - Native `RegisterFunc` bindings returning `quickjs.Value` Promises (never `RegisterHostFunc`!), checking `globalThis.__cellSettled` synchronously before emitting `host_call`.
    - Dual `try { ... } finally { globalThis.__cellSettled = true; }` AND outer `.then/.catch` latch; QuickJS error formatted as `String(e) + "\n" + String(e.stack).slice(0, 4096)`.
    - Unsettled-promise deadlock detection when `ExecutePendingJobs` drains with zero in-flight host calls.
    - Exact top-level binding promotion supporting `const x = 1` in cell 1 followed by `const x = 2` or `const { a, b } = obj` in cell 2 without redeclaration `SyntaxError`.

- [ ] **Step 1: Write failing tests in `internal/codeworker/worker_test.go`**

Pin all contracts (including Review Focus #1):
1. `TestWorker_HandshakeRejectsProtocolOrBuildMismatch`.
2. `TestWorker_AsyncPromiseAllAndTopLevelRedeclaration`: cell 1 declares `const x = 1; let { a, b } = { a: 2, b: 3 }; function add(n) { return n + x; }`; cell 2 runs `const x = 10; const [c, d] = [a, b]; return add(c + d);` -> returns `15` with zero redeclaration `SyntaxError`.
3. `TestWorker_SyncSettlementFenceBlocksDetachedMicrotask`: `Promise.resolve().then(() => __hostCall(...))` queued before `return` emits `0` host RPCs.
4. `TestWorker_StackOverflowOOMAndInterruptRecovery`: same VM survives `SetMaxStackSize(0)` recursion overflow (truncated stack `<= 4096` bytes with error name header), `SetMemoryLimit` OOM, `cancel_cell -> VM.Interrupt()`, and fast `unsettled_promise`.
5. `TestWorker_StructuredCloneRoundTripAndBlobSpill`: round-trips `undefined`, `NaN`, `Infinity`, `-0`, `BigInt`, `Date`, `RegExp`, `Map`, `Set`, `Uint8Array`, circular objects, and a `300 KiB` string spilled via `blob_chunk` frames across worker restart.
6. `TestWorker_RetainedClosureInCell2RunsUnderCell2Gen`: Cell 1 stores `globalThis.later = () => __hostCall("ping", "{}")`; Cell 2 invokes `later()`; emitted `host_call` carries `CellGen == 2`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/codeworker -count=1`  
Expected: FAIL (package does not exist).

- [ ] **Step 3: Add `modernc.org/quickjs v0.27.0` to root `go.mod`/`go.sum` and implement `internal/codeworker` + `cmd/evener/main.go` hook**

Keep `agent/go.mod` completely untouched. Populate `go.sum` cleanly for the added `modernc.org/*` modules.

- [ ] **Step 4: Run worker tests, existing SQLite tests, consumer check, and `CGO_ENABLED=0` cross-builds**

Run:
```bash
go test ./internal/codeworker -count=1 && \
go test ./cmd/evener-doctor/... ./cmd/evener-hub/internal/hubcore/... -count=1 && \
scripts/gate/go-module-consumer-check.sh . && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/evener && \
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/evener
```
Expected: All PASS, zero regressions.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum agent/codemodewire/protocol.go internal/codeworker/ cmd/evener/main.go
git commit -m "feat(codeworker): add modernc.org/quickjs _code-worker subcommand and structured-clone codec"
```

---

### Task 7: Root-Tree `codeWorkerPool` (VM-Suspension CPU Permits, Subtree RSS Watchdog, Retirement Close)

**Files:**
- Create: `agent/internal/codemode/pool.go`
- Create: `agent/internal/codemode/rss_linux.go`
- Create: `agent/internal/codemode/rss_darwin.go`
- Create: `agent/internal/codemode/rss_other.go`
- Create: `agent/internal/codemode/pool_test.go`
- Modify: `agent/session.go` (hold `codeWorkerPool` on `Session`, inherited down delegate tree)
- Modify: `agent/session_close.go` (`closeTerminal` and `releaseForRetirement` close `codeWorkerPool` for root owner)

**Interfaces:**
- Consumes: `execenv.PipeArgvExecutor`, `sandbox.CodeWorkerWrapper` (Task 5), `codemodewire.Frame` (Task 6).
- Produces:
  - `type codemode.PoolConfig struct { MaxActiveCPU int; MaxLiveWorkers int; IdleTTL time.Duration; RSSCeilingBytes int64; SpawnFn func(ctx context.Context) (*execenv.PipeHandle, error); BuildID string }` (defaults: `MaxActiveCPU = 4`, `MaxLiveWorkers = 16`, `IdleTTL = 5*time.Minute`, `RSSCeilingBytes = 512<<20`).
  - `func codemode.NewWorkerPool(cfg PoolConfig) *codemode.WorkerPool`
  - `func (p *WorkerPool) Acquire(ctx context.Context, sessionID string) (*codemode.WorkerLease, error)` — returns warm worker for `sessionID` or spawns one (LRU-evicting idle workers first when `live == MaxLiveWorkers`), verifies `init` handshake, and runs subtree RSS watchdog during active cells.
  - `func (l *WorkerLease) ReleaseCPUPermit()` / `func (l *WorkerLease) AcquireCPUPermit(ctx context.Context) error` — released ONLY when QuickJS VM is fully suspended (zero runnable jobs) and reacquired before pumping any waking response.
  - `func (p *WorkerPool) ReserveDescendantSlot() (release func(), ok bool)` — atomic headroom check before spawning a child that carries `run_code`.
  - `func (p *WorkerPool) CloseSessionWorker(sessionID string)` and `func (p *WorkerPool) Close()` — invoked by `Session.closeTerminal` AND `Session.releaseForRetirement`.

- [ ] **Step 1: Write failing tests in `agent/internal/codemode/pool_test.go`**

Test cases (using fake pipe worker + real child process test for RSS):
1. `TestWorkerPool_IdleEvictionAndLRUDoesNotEvictActiveWorker`.
2. `TestWorkerPool_CPUPermitSuspensionAllowsRecursiveChildren`: with `MaxActiveCPU = 1, MaxLiveWorkers = 4`, parent suspends (`ReleaseCPUPermit`) while waiting on child; child acquires CPU permit and finishes without deadlock; parent must reacquire CPU permit before pumping waking response.
3. `TestWorkerPool_SubtreeRSSWatchdogKillsInnerAllocatingChild`: verifies Linux `/proc/<pid>/task/*/children` subtree RSS detects memory in a grandchild process while wrapper PID stays small, kills process group, and respawns cleanly.
4. `TestWorkerPool_ClosedOnBothCloseTerminalAndReleaseForRetirement`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/internal/codemode -run 'TestWorkerPool' -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `pool.go`, `rss_{linux,darwin,other}.go`, and wire `Session` close/retirement hooks**

Ensure `rss_linux.go` reads cgroup v2 `memory.current` when present or sums `/proc/<pid>/task/*/children` `statm` RSS; `rss_darwin.go` sums process-tree RSS via `ps`/mach/proc APIs; `rss_other.go` is a no-op stub for `GOOS=windows` compile parity.

- [ ] **Step 4: Run tests and cross-vet**

Run: `go test ./agent/internal/codemode -count=1 && go test ./agent -run 'TestSession.*Retire|TestSession.*Close' -count=1 && GOOS=windows go vet ./agent/internal/codemode`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/internal/codemode/ agent/session.go agent/session_close.go
git commit -m "feat(codemode): add starvation-safe root-tree codeWorkerPool and subtree RSS watchdog"
```

---

### Task 8: Generation-Pinned `code_workspace/`, Confined Blobs, `DoorSynced` Commit, Round-Local Staged Head, Prefix Copy, and `thread/clear`

**Files:**
- Create: `agent/internal/codemode/workspace.go`
- Create: `agent/internal/codemode/blobs_unix.go`
- Create: `agent/internal/codemode/blobs_other.go`
- Create: `agent/internal/codemode/workspace_test.go`
- Modify: `agent/session_tools.go:730-996` (unify `DoorSynced` across `appendToolResults` and `appendCanceledToolResults` for `len(commits)!=0 || skillState!=nil || hasWorkspaceCommit(results)`, separate transcript commit from post-commit reconciliation, track round-local staged head)
- Modify: `agent/fork.go:290-370` (copy all prefix-referenced generations + blobs under `.gc.lock` inside `writeForkChildWithConfig`, covering `ForkSession`, `ForkSessionAtUserTurn`, and `AsideSession`)
- Modify: `agent/delegate_fork_context.go:25-78` (copy parent active generation under `.gc.lock` when child has `run_code`, or emit workspace-empty boundary notice)
- Modify: `cmd/evener/serve_wiring.go:237-285` (preserve `CodeMode`, `ToolMode`, `CodeLLMModel` from `oldMeta.Config` on `thread/clear` while leaving predecessor's `code_workspace/` intact)

**Interfaces:**
- Produces:
  - `type codemode.WorkspaceStore struct` rooted at `<stateDir>/sessions/<sessionID>/code_workspace/` (or in-memory when `stateDir == ""`), with `MaxBlobBytes = 64 << 20`, `SpillThreshold = 256 << 10`.
  - `func (w *WorkspaceStore) PutBlobStream(r io.Reader, maxBytes int64) (sha256Hex string, size int64, err error)` — daemon computes SHA-256, validates strict 64-hex filename, writes via `O_NOFOLLOW` descriptor-relative confined dir handle (regular files only, atomic rename).
  - `func (w *WorkspaceStore) StageGeneration(snapshot []byte, blobHashes []string) (genID string, err error)` — writes immutable `generations/<genID>.json` after blobs are durable.
  - `func (w *WorkspaceStore) PromoteHead(genID string) error` — atomically updates `head.json`.
  - `func (w *WorkspaceStore) LoadGeneration(genID string) ([]byte, error)` and `func (w *WorkspaceStore) LoadHead() (genID string, snapshot []byte, err error)`.
  - `func codemode.CopyPrefixGenerations(srcSessionDir, dstSessionDir string, genIDs []string) error` — acquires shared/exclusive advisory `.gc.lock` (`flock`) across processes and copies every listed retained generation + referenced blobs; returns typed `ErrPrunedGeneration` (distinct from empty workspace) if an older generation was already pruned.

- [ ] **Step 1: Write failing tests (including Review Focus #3)**

1. `TestWorkspaceStore_DaemonHashedConfinedBlobsRejectSymlinks`: symlink planted in `blobs/` is refused via `O_NOFOLLOW`; digest mismatch on read fails closed; 64 MiB quota enforced.
2. `TestWorkspaceCommit_DoorSyncedAtomicAndMultiCellBatchRecovery` (Review Focus #3):
   - Verifies `appendToolResults` uses `DoorSynced` (never `DoorDurable`) when `hasWorkspaceCommit` is true, and never downgrades `use_skill` in the same round.
   - Verifies `head.json` is NOT promoted when `DoorSynced` fails (`absent`), IS promoted when transcript write succeeds even if a post-commit delivery plan errors, and reconciles `retained-unsynced` without duplicating turns.
   - Multi-cell batch (`cell 1 ok -> cell 2 kills worker -> cell 3 reads cell 1 -> cell 4 cancels`): cell 3 rehydrates from round-local staged head, and `appendCanceledToolResults` adopts cell 1 and cell 3's generations cleanly.
3. `TestPrefixCopy_ForkAsideAndDelegateForkContext`: verifies `ForkSession`, `ForkSessionAtUserTurn`, `AsideSession`, and `delegate(fork_context: true)` preserve referenced generations + blobs after deleting the parent session, and fork-of-fork at G1 works after parent deletion.
4. `TestThreadClear_PreservesPredecessorWorkspaceAndCopiesCodeModeConfig`: verifies `thread/clear` starts replacement empty with inherited `CodeMode`/`ToolMode`/`CodeLLMModel` while predecessor `code_workspace/` stays intact and reopenable.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/internal/codemode -run 'TestWorkspace|TestPrefixCopy' -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `WorkspaceStore`, confined blobs, `DoorSynced` commit unification, `writeForkChildWithConfig` hook, `delegate_fork_context`, and `serve_wiring.go`**

- [ ] **Step 4: Run PR 1B full verification gate**

Run: `go test ./agent/sandbox ./agent/execenv ./agent/internal/codemode ./internal/codeworker -count=1 && go test ./agent -run 'TestFork|TestAside|TestWorkspaceCommit|TestDelegateForkContext|TestSkillDelivery' -count=1 && go test ./cmd/evener -run 'TestServe|TestThreadClear' -count=1 && make lint-evenerfuzz`  
Expected: PASS.

- [ ] **Step 5: Commit (PR 1B ready)**

```bash
git add agent/internal/codemode/ agent/session_tools.go agent/fork.go agent/delegate_fork_context.go cmd/evener/serve_wiring.go
git commit -m "feat(codemode): add generation-pinned code_workspace with DoorSynced commits and fork/aside/clear parity"
```

---

# Part 3: PR 1C — `run_code` Host Bridge, Canonical `agents.*`, `ToolMode`, Observability, and Bundled Skill

> Branch from `origin/main` **after** PR 1A, PR 1B, PR `#7908`, and PR `#7910` have merged.

### Task 9: `schema.Turn.CodeCalls`, `ConfigSnapshot`, and Transcript / ATIF / Eval / Doctor Projections

**Files:**
- Modify: `agent/schema/turn.go:451-555` (add `CodeCalls []CodeCallEvidence json:"code_calls,omitempty"` in strict alphabetical JSON-key order between `ClientMutationID` and `CommandInput`; add `CodeCallEvidence`, `CodeToolCallRecord`, `CodeLLMCallRecord`, `CodeAgentCallRecord` with `<= 256 B` `ArgsPreview` and `<= 64 KiB` per-turn total cap helper)
- Modify: `agent/schema/config_snapshot.go:13-78` and `agent/session_config.go` (add `CodeMode bool`, `ToolMode string`, `CodeLLMModel string`, and engine-only `CodeWorkerCommand []string json:"-"`)
- Modify: `agent/internal/atif/atif.go:162-193` (include `TurnToolResults.Usage` / `Turn.CodeCalls` sub-LM metrics in step and trajectory totals)
- Modify: `agent/eval.go:90-115` and `agent/events/payloads.go` (observe sub-LM usage in `evalCollector`)
- Modify: `internal/apptranscript/apptranscript.go`, `internal/transcriptindex/build.go`, `agent/doctor/transcript.go` (project `Turn.CodeCalls` cleanly, keep `TurnToolResults.Model` empty so `stampTurn` never overwrites `r.Model`, count nested calls separately from provider tool calls in `doctor`, preserve public turn numbering and lossless round-trip)

**Interfaces:**
- Produces:
  - `schema.Turn.CodeCalls []schema.CodeCallEvidence` (`json:"code_calls,omitempty"`, excluded from `expandHistory`).
  - `schema.BoundCodeCallsEvidence(in []schema.CodeCallEvidence) []schema.CodeCallEvidence` — enforces `<= 256 B` per `ArgsPreview` and `<= 64 KiB` total serialized JSON per turn with `OmittedCalls` counter.
  - `schema.ConfigSnapshot.{CodeMode, ToolMode, CodeLLMModel}` round-tripping identically with `SessionConfig`.

- [ ] **Step 1: Write failing tests**

1. `TestReadSessionTranscriptExpansionLosslesslyReturnsEverySemanticTurn` extended with a `TurnToolResults` carrying `CodeCalls` + `Usage` -> byte-identical public transcript line + alphabetical key order intact.
2. `TestExpandHistory_ExcludesTurnCodeCalls` -> outbound provider messages contain zero `CodeCalls` bytes.
3. `TestATIFAndEvalCollector_CountSubLMUsageOnToolResults` -> ATIF export and `evalCollector` include 100% of `TurnToolResults.Usage` (including multi-model breakdown in `Turn.CodeCalls[*].LLMCalls`) without clobbering `transcriptindex` `r.Model`.
4. `TestDoctorAndApptranscript_ProjectCodeCallsWithoutShiftingTurnNumbers`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/schema ./agent/internal/atif ./internal/apptranscript ./internal/transcriptindex ./agent/doctor -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `Turn.CodeCalls`, `ConfigSnapshot` fields, and projections**

- [ ] **Step 4: Run tests**

Run: `go test ./agent/schema ./agent/internal/atif ./internal/apptranscript ./internal/transcriptindex ./agent/doctor -count=1 && go test ./agent -run 'TestReadSessionTranscriptExpansion|TestConfigSnapshot|TestEvalCollector' -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/schema/ agent/session_config.go agent/internal/atif/ agent/eval.go agent/events/payloads.go internal/apptranscript/ internal/transcriptindex/ agent/doctor/
git commit -m "feat(schema,audit): add bounded Turn.CodeCalls evidence and ATIF/eval/doctor sub-LM usage rollup"
```

---

### Task 10: `Session.execNestedTool` (Arrival-Ordered Barriers, Hook Parity, Goal Progress, Escalations, `delegate_send`, 1-Image Forwarding)

**Files:**
- Create: `agent/session_codemode_nested.go`
- Create: `agent/session_codemode_nested_test.go`
- Modify: `agent/session_tools.go` (share dispatch core with `execNestedTool`, support `ctxOuterToolCallID`)
- Modify: `agent/session_tools_delegate.go:80-92` (prefer `ctxOuterToolCallID` over `ctxToolCallID` when queuing delivery commits)
- Modify: `agent/session_goal.go:190-206` (derive `run_code` progress from settled nested actions rather than outer `!ReadOnly`)
- Modify: `agent/session_escalation.go:175-240`, `agent/events/payloads.go:390-400`, `appwire/types_thread.go:568-585`, `cmd/evener/serve.go:1231-1240` (optional `OuterCallID`/`InnerCallID` on escalation events and `outerTurnCtx` wait without tripping cell wall-clock timeout)

**Interfaces:**
- Consumes: `ExecResult.{StructuredValue, ImageSourcePath, PrivateEvidence, BreakerHint}` (Task 4), `schema.CodeToolCallRecord` (Task 9).
- Produces:
  - `type nestedCallScheduler struct` — arrival-ordered FIFO scheduler: consecutive `t.ReadOnly` calls run concurrently; any `!t.ReadOnly` call waits for all earlier admitted calls and runs exclusively before later admissions; `manage_worktree` additionally blocks concurrent `agents.*` environment selection until `swapEnvAndRefresh` completes.
  - `func (s *Session) execNestedTool(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, pauseTimer func(bool), req NestedToolRequest) NestedToolOutcome`
  - Preserves: `PreToolUse` `continue:false` = single-call refusal (no turn stop); `PostToolUse`/`PostToolUseFailure` `continue:false` = latch `s.toolHookStop` + cancel cell; `PostToolBatch` receives settled nested summary; `ctxOuterToolCallID` routes `tools.delegate_send` commits to `outerRunCodeCallID`; conservative terminal job settlement only when persisted outer result includes non-truncatable `(job_id, terminal_status)` footer; serialized 1-at-a-time nested escalation with paused cell timer; 1-image forwarding handle (`ImageSourcePath` propagated).

- [ ] **Step 1: Write failing tests in `agent/session_codemode_nested_test.go`**

1. `TestNestedScheduler_SerializesEditsAndOrdersReadAfterWrite`: two concurrent `edit_file` calls on the same file both apply cleanly (no lost edit); a read admitted after a write observes the post-write content; `manage_worktree` drains earlier reads and blocks concurrent `agents.*` env selection.
2. `TestExecNestedTool_HookSemantics`: `PreToolUse` `continue:false` rejects only that nested call while cell continues; `PostToolUse` `continue:false` latches `s.toolHookStop` and cancels remaining nested admissions.
3. `TestExecNestedTool_DelegateSendQueuesCommitUnderOuterCallID`: waiting `tools.delegate_send(..., max_wait_ms > 0)` commits cleanly via `takeDelegateDeliveryCommits` on outer `run_code` `call.ID` (zero stranded `c.deliveries`).
4. `TestExecNestedTool_GoalProgressTracksSettledNestedMutations`: empty/read-only `run_code` reports `toolResultsMadeProgress == false`; cell that executes `write_file` then throws reports `true`.
5. `TestExecNestedTool_EscalationPausesCellTimerSerializesCardsAndCarriesOuterInnerIDs`.
6. `TestExecNestedTool_JobSettlementConservativeOnSwallowedResult`: nested `job_status` terminal observation leaves notification pending when JS discards/throws, and settles it when surfaced in the non-truncatable outer footer.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent -run 'TestNestedScheduler|TestExecNestedTool' -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `session_codemode_nested.go` and wire `session_tools_delegate.go`, `session_goal.go`, `session_escalation.go`, `appwire/types_thread.go`, `cmd/evener/serve.go`**

- [ ] **Step 4: Run tests**

Run: `go test ./agent -run 'TestNestedScheduler|TestExecNestedTool|TestEscalation|TestGoal|TestDelegateSend' -count=1 && go test ./appwire ./cmd/evener -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/session_codemode_nested*.go agent/session_tools.go agent/session_tools_delegate.go agent/session_goal.go agent/session_escalation.go agent/events/payloads.go appwire/types_thread.go cmd/evener/serve.go
git commit -m "feat(agent): implement arrival-ordered Session.execNestedTool with hook, goal, escalation, and commit parity"
```

---

### Task 11: `run_code` Tool, Multiplexed Host Bridge, `artifacts.*`, `llm.*`, JS Bootstrap, and Tree-Wide `RootCodeBudget`

**Files:**
- Create: `agent/internal/codemode/budget.go` (atomic `RootCodeBudget` reserving/reconciling tree queries, agents, tokens, and deadline across all descendants + `workspace.budget()`)
- Create: `agent/internal/codemode/catalog.go` (BM25 `tools.search`, `tools.list`, and `<= 16 KiB` JSON-Schema-to-`.d.ts` `tools.describe`)
- Create: `agent/internal/codemode/bootstrap.js` (`tools` Proxy, `artifacts`, `llm.query`/`llm.map`, `agents.run`/`agents.spawn`, `text`/`print`/`console.log`/`image`/`store`/`load`/`workspace`, `chunks`/`lines`/`grepLines`, typed `ToolError`/`SchemaValidationError`/`LimitError`)
- Create: `agent/internal/codemode/bridge.go` (cell execution driver, ingress caps: `max_frame_bytes=4 MiB`, `max_outstanding_host_calls=32`, `max_uncompressed_output_bytes=8 MiB`, VM-suspension CPU permit handoff, cell settlement fence cancelling & joining all in-flight RPCs)
- Create: `agent/session_tools_codemode.go` (registers `run_code` tool with `ReadOnly: false`, `CodeForbidden: true`, integrates `artifacts.*` through shared `read_transcript` `PreToolUse`/`PostToolUse` admission, rolls completed `llm.*` `Usage` onto outer `TurnToolResults.Usage`, surfaces launched background handles on error, handles `PrivateEvidence` realm taint)
- Modify: `agent/tool_web_fetch.go:390-405`, `agent/internal/contextmgr/summarize_route.go:224-252`, `agent/session_model_call.go` (charge active `RootCodeBudget` from context on all outbound LLM requests)

**Interfaces:**
- Consumes: `singlecall.Caller` (Task 3), `codemode.WorkerPool` (Task 7), `codemode.WorkspaceStore` (Task 8), `Session.execNestedTool` (Task 10), `agent/internal/artifactstore`.
- Produces:
  - `run_code` tool (`code: string`, optional `timeout_ms`, optional `max_output_tokens`, default `4_000` tokens).
  - `codemode.WithRootBudget(ctx, budget)` / `codemode.ChargeRootBudget(ctx, estTokens)` — threaded into `singlecall`, descendant model rounds, `web_fetch`, and descendant compaction summarization.
  - `artifacts.*` routed through `read_transcript` hook/ref admission so `PreToolUse` denials/rewrites apply identically to direct `read_transcript`.

- [ ] **Step 1: Write failing tests (including Review Focus #2)**

1. `TestCodeModeBridge_PromiseAllEarlyRejectCancelsAndJoinsSlowSiblings` (Review Focus #2): fast call rejects while slow mock tool + mock `llm.query` are mid-flight; verifies both sibling contexts cancel and join before `run_code` returns, with `goleak` reporting zero leaked goroutines.
2. `TestCodeModeBridge_ArtifactsHonorsReadTranscriptPreToolUseHook`: `PreToolUse` denying `read_transcript` blocks `artifacts.read` / `artifacts.search` identically.
3. `TestCodeModeBridge_IngressCapsAndArtifactOverflow`: >`8 MiB` streamed output drops excess with truncation marker instead of exhausting memory; `image()` called twice throws `LimitError`.
4. `TestRootCodeBudget_ChargesSinglecallWebFetchAndDescendantCompaction`: verifies atomic reservation prevents concurrent overspend across `llm.map`, `web_fetch`, and child model rounds.
5. `TestCatalog_SearchAndDescribeDTS`: verifies BM25 ranking and `<= 16 KiB` `.d.ts` rendering from live provider-visible schemas.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/internal/codemode -run 'TestCodeModeBridge|TestRootCodeBudget|TestCatalog' -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `budget.go`, `catalog.go`, `bootstrap.js`, `bridge.go`, `session_tools_codemode.go`, and `RootCodeBudget` hooks**

- [ ] **Step 4: Run tests**

Run: `go test ./agent/internal/codemode -count=1 && go test ./agent -run 'TestRunCode|TestCodeMode|TestWebFetch|TestSummarize' -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/internal/codemode/ agent/session_tools_codemode.go agent/tool_web_fetch.go agent/internal/contextmgr/summarize_route.go agent/session_model_call.go
git commit -m "feat(codemode): wire run_code host bridge, artifacts admission, llm.map, and tree-wide RootCodeBudget"
```

---

### Task 12: Canonical Local-Branch `agents.run` / `agents.spawn` (`InlineOnly` Generation, Executor `PacketUpdate` Suppression, Safe Teardown & Worktree Disposal)

**Files:**
- Create: `agent/delegate_inline.go`
- Create: `agent/delegate_inline_test.go`
- Modify: `agent/session_tools_hub.go:337-418` (expose inline mode strictly through the authorized local `ordinary` branch of canonical `delegate` dispatch so hub-only Managers reject `agents.run`)
- Modify: `agent/delegate_delivery.go:495-546, 880-950, 1395-1497` (guard `newHeadDeliveryPlanLocked`, `ReplayDeliveries`, and `flushPendingDelegateDeliveries` so `InlineOnly` activation generations never emit L1 parent wakes)
- Modify: `agent/session_tools_communicate.go:154-162` (suppress `deps.postDelegateUpdate` at executor level for `InlineOnly` generations, logging progress to cell telemetry without touching `PendingDeliveries`)
- Modify: `agent/delegate_tree_stop.go:158-247` (add generation-fenced compare-and-stop `StopSubtreeGeneration(actor, targetID, expectedGen)` + serialized stop queue across single `c.stop` slot)
- Modify: `agent/session_tools_jobs.go:142-227`, `agent/subagents.go:449-624` (add `Tools []string` narrowing on `delegateArgs` feeding into `subagentToolScopeIsReadOnly`, default `agents.*` omitted `agent_type` to `"default"`)
- Modify: `internal/bundled/agents/subagent.md:6` (add `run_code` to `subagent` tool allowlist)
- Create: `internal/bundled/agents/code_explorer.md` (`tools: [glob, grep, read_file, list_dir, run_code]`, no `shell`, read-only sandbox floor)

**Interfaces:**
- Consumes: `delegateTreeController.{ReserveCreate, RegisterInlineWaiter, CommitStart, ClaimIdleRuntimeRelease}`, `teardownChildSession`, `disposeUnchangedLaneMechanics`, `RootCodeBudget` (Task 11), `codeWorkerPool.ReserveDescendantSlot` (Task 7).
- Produces:
  - `func (s *Session) runInlineDelegate(ctx context.Context, outerCallID, cellID string, args InlineDelegateArgs) (InlineDelegateHandle, error)` — authorizes via canonical local `delegate` branch (including `PreToolUse` hook and hub-only Manager `!ordinary` check), validates `opts.schema` with closed `CompileUntrustedJSONSchema`, reserves descendant worker headroom, attaches `RegisterInlineWaiter` before `CommitStart`, stamps `{OwnerCellID, OwnerCallID, InlineOnly: true}` on the activation generation, and queues settled commits under `outerCallID`.
  - Teardown partitions settled vs running children: settled children keep their `outerCallID` commits for `appendToolResults`; running/aborted children withdraw waiters, abort queued commits BEFORE `StopSubtreeGeneration` (preventing `stop.deliveries` self-deadlock), wait for quiescence, unhook/close idle resident `*Session` via `ClaimIdleRuntimeRelease` + `teardownChildSession` (`allowControllerClose = false`), and safely dispose clean worktrees while preserving and returning dirty/ahead lane info.

- [ ] **Step 1: Write failing tests in `agent/delegate_inline_test.go` (including Review Focus #2 and #4)**

1. `TestInlineDelegate_HubOnlyManagerRefusedIdenticallyToDirectDelegate` (Review Focus #4).
2. `TestInlineDelegate_PacketUpdateNeverLeaksL1WakeOrDeadlocks`: child calls `communicate(next="send_and_continue")` twice then `communicate(next="send_and_end_turn", output={...})`; parent `agents.run` receives structured `data` with zero parent L1 wakes even after `flushPendingDelegateDeliveries`.
3. `TestInlineDelegate_ParallelSpawnAbortAvoidsStopSlotBusyAndDeliveriesSelfDeadlock`: cell spawns 3 parallel children; child A settles (queueing commit), cell times out while B and C run; teardown aborts B/C commits first, serializes generation-fenced stops without `errDelegateTargetBusy` or deadlock, keeps A's commit cleanly on outer turn, and leaves zero orphan children.
4. `TestInlineDelegate_CompareAndStopRejectsStaleTeardownAfterDelegateSendReactivation`.
5. `TestInlineDelegate_WorktreeTeardownClosesResidentSessionAndPreservesDirtyEdits`: clean aborted lane is unhooked (`ClaimIdleRuntimeRelease` + `teardownChildSession`) and removed; dirty lane is preserved and its `worktree` info returned.
6. `TestInlineDelegate_DefaultRoleInheritsRunCodeAndMCPsAndOptsToolsEnforcesReadOnlyFloor`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent -run 'TestInlineDelegate' -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `delegate_inline.go` and update delegate controller, hub tool, communicate, subagents, and bundled agents**

- [ ] **Step 4: Run delegate and inline test suites**

Run: `go test ./agent -run 'TestInlineDelegate|TestDelegateDelivery|TestDelegateTree|TestDelegateResource|TestHubDelegate|TestShippedPromptsOnlyNameToolsTheSessionHas' -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/delegate_inline*.go agent/session_tools_hub.go agent/delegate_delivery.go agent/session_tools_communicate.go agent/delegate_tree_stop.go agent/session_tools_jobs.go agent/subagents.go internal/bundled/agents/
git commit -m "feat(delegate): add generation-scoped InlineOnly cell-owned delegates for agents.run and agents.spawn"
```

---

### Task 13: `ToolMode`, Prepared-Request Admission, Prompt Consistency, Compaction Restore, CLI Flags, Bundled Skill, and Evergreen Docs

**Files:**
- Modify: `agent/session_tool_definitions.go` (`rebuildToolDefsCache` for `hybrid`, `code_mode_only`, `direct`; PR `#7908` Tier-2 stub for `run_code` in `hybrid`; advertise `run_code` + 6 direct control/lifecycle tools in `code_mode_only`)
- Modify: `agent/session_model_call.go` (snapshot prepared-request admitted canonical/wire map and suppress outer `req.WebSearch` in `code_mode_only` unless explicitly configured)
- Modify: `agent/session_tool_round.go` and `agent/session_tools.go` (thread prepared-request admitted tool map into `execToolBatch -> execTool`; reject unadvertised hidden direct calls cleanly; suggest only direct-wire tools via reverse-mapped canonical names)
- Modify: `agent/session_prompts.go:246-278` (keep session capabilities for tools reachable directly OR via `run_code` so Manager/memory/delegation/worktree rules stay intact with zero edits to `system.md.tmpl`; reverse-map `s.cachedToolDefs` for direct-wire sets and exclude `tools.*`-callable tools from `UnavailableProfileToolNames` in `code_mode_only`)
- Modify: `agent/subagents.go:604-624` (resolve inherited `ToolMode` after computing final child ceiling; fall back to `direct` when `run_code` is absent from child ceiling)
- Modify: `agent/session_compaction.go` and `agent/transcript_read.go:218-290` (include active `workspace_gen_id` + L2 manifest in Layer 3 checkpoints; scan raw pre-compaction `transcriptEntries` on restore, ignoring synthetic interrupted repair turns)
- Modify: `agent/skill/availability.go` and `agent/session_guide_disclosures.go` (register `using-code-mode` in `IsAutoDisclosedGuideSkill`, trigger in `maybeDiscloseGuidesForToolRound` on `> 100 KiB` `artifact:` truncation, `>= 15` MCP tools, or `ToolMode == "code_mode_only"` preload)
- Create: `internal/bundled/skills/using-code-mode/SKILL.md` (`< 400` tokens, original Evener collaborator prose, `"Use when ..."` trigger-only description)
- Modify: `cmd/evener/launch_flags.go`, `cmd/evener/run.go`, `cmd/evener/serve.go` (`--code-mode`, `--tool-mode`, `--code-llm-model`)
- Modify: `docs/product/subsystems.md` (document `run_code`, `codeWorkerPool`, `code_workspace/`, `singlecall`, and `InlineOnly` delegate ownership in S09/S12/S14)

**Interfaces:**
- Consumes: PR `#7908` Tier-2 stub deferral, PR `#7910` `IsAutoDisclosedGuideSkill` + `maybeDiscloseGuidesForToolRound`, Tasks 8–12.
- Produces: Complete end-to-end `evener run --code-mode` / `--tool-mode=code_mode_only` / `evener serve` experience.

- [ ] **Step 1: Write failing tests (including Review Focus #4)**

1. `TestToolMode_HybridRegistersRunCodeAsTier2StubWithZeroTurn1SystemPromptDelta`.
2. `TestToolMode_CodeModeOnlyEnforcesDirectDispatchAllowsGoalAndImageAndSuppressesOuterWebSearch`: hidden direct `read_file` is rejected; `update_goal` and `run_code` with `image(mediaRef)` succeed; late MCP connection updates prepared request cleanly; `UnavailableProfileToolNames` omits `tools.*`-callable tools while `ManagerEnabled` / `MemorySaves` / `CanDelegate` stay intact; OpenAI wire-mapped surface `.HasTool` resolves canonical names accurately.
3. `TestToolMode_ExplorerInheritingCodeModeOnlyFallsBackToDirect` (Review Focus #4).
4. `TestCompactionAndRestore_RecoversWorkspaceGenIDFromRawTranscript`.
5. `TestAutoDisclosure_UsingCodeModeTriggersOnLargeArtifactAnd15MCPTools`.
6. `TestCLI_CodeModeFlagsReachSessionConfig`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent -run 'TestToolMode|TestCompactionAndRestore_RecoversWorkspace|TestAutoDisclosure_UsingCodeMode' -count=1`  
Expected: FAIL.

- [ ] **Step 3: Implement `ToolMode`, prompt consistency, compaction/restore, CLI flags, `using-code-mode` skill, and `docs/product/subsystems.md` update**

- [ ] **Step 4: Run prompt, tool, and CLI verification tests**

Run: `go test ./agent -run 'TestToolMode|TestCompaction|TestAutoDisclosure|TestShippedPromptsOnlyNameToolsTheSessionHas|TestSystemPrompt|TestOneShotOmitsCeremonyTools' -count=1 && go test ./cmd/evener -count=1`  
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/ internal/bundled/skills/using-code-mode/ cmd/evener/ docs/product/subsystems.md
git commit -m "feat(agent,cli): wire ToolMode, CodeModeOnly enforcement, compaction restore, and using-code-mode skill"
```

---

### Task 14: End-to-End Real-Sandbox Security, Direct-vs-Nested Parity, and Concurrency Verification Suite

**Files:**
- Create: `internal/codeworker/bwrap_security_test.go` (real Linux `bwrap --tmpfs /` containment tests using a compiled `evener` test binary + `darwin` Seatbelt tag tests for macOS CI/host verification)
- Create: `agent/codemode_integration_test.go` (end-to-end scripted-provider sessions testing Hybrid, `CodeModeOnly`, persistent L2 workspace across turns & restart, `llm.map`, `singlecall` zero-tool wire inspection, `Turn.CodeCalls` + ATIF + `evalCollector` + `apptranscript` token equality)
- Create: `agent/codemode_agents_test.go` (end-to-end depth-2 recursive `agents.run` -> child `run_code` -> `llm.query`, direct-vs-nested read-only parity proving protected workspace bytes unchanged while scratch writes succeed and MCPs remain preserved)

- [ ] **Step 1: Write all end-to-end security, parity, and concurrency tests**

Assert every item in Spec §7 Gate #5:
- Zero FS/network (`--sandbox-net off`)/env-credential escape inside real Linux `bwrap` (and real macOS Seatbelt on `darwin`).
- Zero `file://` schema-ref reads across `singlecall`, `agents.run`, `tools.delegate`, `llm.Generate`, and `registry.Register`.
- Direct-vs-nested parity for read-only sessions (workspace unchanged, scratch writes succeed, MCP set preserved) and hub-only Managers (`agents.run` refused).
- Zero `WebSearch` or `Transport.Body` tool leaks on `singlecall` and `CodeModeOnly`.
- Zero leaked L1 wakes, deadlocked stops, live-session worktree deletions, or stranded `tools.delegate_send` commits.
- Zero lost edits or read-after-write hazards under `Promise.all`.
- Exact token-count equality across `SessionMetrics`, `apptranscript.UsageTotalFromFile`, `transcriptindex`, `atif.Convert`, and `evalCollector`.

- [ ] **Step 2: Run full end-to-end suite, `make lint-evenerfuzz`, and `go-module-consumer-check.sh`**

Run:
```bash
go test ./internal/codeworker -count=1 && \
go test ./agent -run 'TestCodeMode|TestInlineDelegate|TestToolMode|TestNestedScheduler|TestExecNestedTool' -count=1 && \
scripts/gate/go-module-consumer-check.sh && \
make lint-evenerfuzz
```
Expected: All PASS, zero leaked goroutines (`goleak`), zero warnings.

- [ ] **Step 3: Commit (PR 1C ready)**

```bash
git add internal/codeworker/bwrap_security_test.go agent/codemode_integration_test.go agent/codemode_agents_test.go
git commit -m "test(codemode): add real-sandbox security, direct-vs-nested parity, and depth-2 RLM integration suite"
```

---

## Self-Review Checklist Verified Against Spec

1. **Spec coverage:** Every requirement in §§1–7 of `docs/superpowers/specs/2026-11-28-code-mode-rlm-design.md` maps directly to Tasks 1–14: closed schema compiler (Task 1), provider strict negotiation + wire-body zero-tool guard (Task 2), `singlecall` (Task 3), `StructuredValue` + MCP `StructuredContent` + read builtins (Task 4), `CodeWorkerPolicy` + `PipeArgvExecutor` (Task 5), `modernc.org/quickjs@v0.27.0` `_code-worker` + Phase 0 lessons + structured-clone codec (Task 6), `codeWorkerPool` + subtree RSS + retirement close (Task 7), generation-pinned `code_workspace/` + `DoorSynced` + staged head + `ForkSession`/`AsideSession`/`delegate(fork_context)`/`thread/clear` (Task 8), `Turn.CodeCalls` + ATIF/`evalCollector`/doctor/projections (Task 9), `execNestedTool` + arrival-ordered barriers + hooks + goal progress + `delegate_send` + job settlement + pauseable escalation + 1-image forwarding (Task 10), `run_code` bridge + `artifacts.*` + `llm.map` + `RootCodeBudget` (Task 11), canonical local-branch `agents.run`/`spawn` + `InlineOnly` + `PacketUpdate` suppression + safe teardown/worktree disposal + `code_explorer` (Task 12), `ToolMode` + post-ceiling resolution + prompt consistency + compaction restore + CLI + `using-code-mode` skill + evergreen docs (Task 13), real-sandbox security & parity suite (Task 14).
2. **Type & interface consistency:** `CompileUntrustedJSONSchema`, `NegotiateStrict`, `RequireNoTools`, `singlecall.Request`/`Result`, `StructuredResult`, `CodeWorkerWrapper`, `PipeArgvExecutor`, `WorkerPool`/`WorkerLease`, `WorkspaceStore`/`CopyPrefixGenerations`, `Turn.CodeCalls`, `execNestedTool`, `RootCodeBudget`, and `runInlineDelegate` match verbatim across every `Produces`/`Consumes` block.
3. **Review Focus coverage:** All 5 Review Focus items are explicitly tested in Tasks 1, 6, 8, 11, 12, and 13.
4. **Testing discipline:** Zero phrasing/copy assertions; real `bwrap` tests; scripted LLM boundaries; explicit `CGO_ENABLED=0` and `GOOS=windows` compile checks.

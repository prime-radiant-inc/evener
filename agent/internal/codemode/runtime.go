package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/llm"
)

// Typed error codes surfaced on NestedToolOutcome.ErrorCode and
// schema.CodeToolCallRecord.ErrorCode.
const (
	CodeErrRejected      = "rejected"
	CodeErrValidation    = "validation"
	CodeErrBreakerParked = "breaker_parked"
	CodeErrSandboxDenied = "sandbox_denied"
	CodeErrHookStopped   = "hook_stopped"
	CodeErrCanceled      = "canceled"
	CodeErrToolError     = "tool_error"
	CodeErrPolicyDenied  = "policy_denied"
)

// ToolDescriptor describes one registered session tool for codemode admission
// and catalog generation.
type ToolDescriptor struct {
	CanonicalName string
	ReadOnly      bool
	Definition    llm.ToolDefinition
}

// NestedCallContext carries outer-turn/cell correlation into host callbacks.
type NestedCallContext struct {
	OuterTurnCtx context.Context
	OuterCallID  string
	InnerCallID  string
	CellID       string
}

// AgentHost is the optional inline-delegate host seam. When nil, agents.* calls
// return ErrAgentsUnavailable.
type AgentHost interface {
	Run(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req BridgeAgentRunRequest) (BridgeAgentResult, error)
	Spawn(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error)
	Send(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req BridgeAgentSendRequest) (BridgeAgentResult, error)
	Wait(ctx context.Context, id string) (BridgeAgentResult, error)
	Stop(ctx context.Context, id string) (any, error)
	TeardownCell(ctx context.Context, cellID string) []string
}

// ArtifactStore retains oversized tool output and arbitrary byte payloads.
type ArtifactStore interface {
	Put(data []byte) (string, error)
	RetainToolArtifact(res *tool.ExecResult) string
}

// ReadTracker preserves read-before-write parity for confined Node fs
// operations without exposing session locks.
type ReadTracker interface {
	WasRead(env execenv.ExecutionEnvironment, path string) bool
	RecordRead(path string)
	RecordChange(path string, deleted bool)
	ClearSubtree(env execenv.ExecutionEnvironment, path string)
}

// Deps holds immutable session configuration and concrete side-effect
// collaborators injected into Runtime at construction time.
type Deps struct {
	SessionID                 string
	CodeModeEnabled           bool
	DirectMode                bool
	ResultToolName            string
	ReadBeforeWriteWarningMsg string

	Artifacts ArtifactStore
	Reads     ReadTracker

	TranscriptSources  func() *transcripttool.Sources
	EmitActivity       func(ev events.CodeCallActivityData)
	NotifyToolWatch    func(toolName, callID string, args json.RawMessage, output, errText string, toolState json.RawMessage)
	CompleteSingleShot func(ctx context.Context, req singlecall.Request) singlecall.Result
}

// HostState is a point-in-time snapshot of mutable session flags and runtime
// references read by Runtime without exposing locks.
type HostState struct {
	SessionWorkDir   string
	Clock            clock.Clock
	ClosingOrClosed  bool
	ToolHookStopped  bool
	Env              execenv.ExecutionEnvironment
	HasPreToolHooks  bool
	HasPostToolHooks bool
	ToolNameMap      map[string]string
	RunCodeLimit     schema.ToolOutputLimit
}

// CatalogSnapshot captures the session's current tool descriptors and catalog
// metadata for run_code catalog generation.
type CatalogSnapshot struct {
	Tools                  []ToolDescriptor
	NameMap                map[string]string
	MCPNamespaces          map[string]string
	ShellNestedDescription string
}

// NestedToolDispatch describes one admitted nested tool call and its optional
// escalation gate (preserving escMu/pauseTimer ownership inside codemode).
type NestedToolDispatch struct {
	Meta           NestedCallContext
	Call           llm.ToolCallData
	EscalationCall llm.ToolCallData
	BeforeEscalate func() (proceed bool, release func())
}

// SessionHost provides the narrow session callbacks required by Runtime.
// All methods are safe to call without holding external locks.
type SessionHost interface {
	State() HostState
	LookupTool(name string) (canonical string, desc ToolDescriptor, ok bool)
	Catalog() CatalogSnapshot
	AdmitExecution(outerTurnCtx context.Context, checkLease bool) error
	RunPreToolHooks(ctx context.Context, meta NestedCallContext, call *llm.ToolCallData, prep toolexec.PrepareResult) (early *tool.ExecResult, updated map[string]any)
	RunPostToolHooks(ctx context.Context, meta NestedCallContext, call llm.ToolCallData, res tool.ExecResult) (replacement *tool.ExecResult, stopped bool, stopReason string)
	DispatchNestedTool(cellCtx context.Context, req NestedToolDispatch) tool.ExecResult
}

// PoolInputs holds the inputs needed to resolve a session's root-tree code
// worker pool.
type PoolInputs struct {
	CodeMode          bool
	CodeWorkerCommand []string
	Pool              *WorkerPool
	PoolInherited     bool
	Clock             clock.Clock
	Env               execenv.ExecutionEnvironment
	PreProbedFacts    *sandbox.HostFacts
	ContextFacts      func() (sandbox.HostFacts, bool)
	Prober            sandbox.Prober
	ProbeHost         func() sandbox.HostFacts
}

// WorkerFactsFromPolicy extracts the minimal HostFacts required by
// sandbox.NewCodeWorkerWrapper from an already-resolved enforcing policy,
// avoiding a duplicate RealProber.Probe() during session startup.
func WorkerFactsFromPolicy(rp *sandbox.ResolvedPolicy) (sandbox.HostFacts, bool) {
	if rp == nil || !rp.Enforced() || rp.Unconfirmed() {
		return sandbox.HostFacts{}, false
	}
	switch rp.Backend {
	case sandbox.BackendBwrap:
		if bin := rp.HostBinaryPath(); bin != "" {
			return sandbox.HostFacts{
				OS:           "linux",
				BwrapPath:    bin,
				BwrapCapable: true,
			}, true
		}
	case sandbox.BackendSeatbelt:
		if bin := rp.HostBinaryPath(); bin != "" {
			return sandbox.HostFacts{
				OS:              "darwin",
				SandboxExecPath: bin,
			}, true
		}
	}
	return sandbox.HostFacts{}, false
}

func probeSandboxHostForEnv(env execenv.ExecutionEnvironment, fallback func() sandbox.HostFacts) sandbox.HostFacts {
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok && local.LoginPATH != "" {
		return sandbox.RealProber{CommandPATH: local.LoginPATH}.Probe()
	}
	if fallback != nil {
		return fallback()
	}
	return sandbox.RealProber{}.Probe()
}

// ResolveWorkerHostFacts returns the HostFacts to wrap the code worker binary
// with and reports whether those facts represent a full probe suitable for
// seeding session sandbox state.
func ResolveWorkerHostFacts(in PoolInputs) (sandbox.HostFacts, bool) {
	if in.PreProbedFacts != nil {
		return *in.PreProbedFacts, true
	}
	if in.Prober != nil {
		return in.Prober.Probe(), true
	}
	if in.ContextFacts != nil {
		if facts, ok := in.ContextFacts(); ok {
			return facts, true
		}
	}
	if le, ok := in.Env.(*execenv.LocalExecutionEnvironment); ok {
		if facts, ok := WorkerFactsFromPolicy(le.Sandbox); ok {
			return facts, false
		}
	}
	return probeSandboxHostForEnv(in.Env, in.ProbeHost), true
}

// ResolveWorkerPoolWithFacts resolves the shared root-tree code worker pool for
// a session and reports whether this session owns pool-wide teardown.
//
// When in.CodeMode is enabled and in.CodeWorkerCommand is configured (and no
// pool was supplied or inherited), it wires a real SpawnFn wrapped in
// sandbox.NewCodeWorkerWrapper over execenv.PipeArgvExecutor with a scrubbed
// environment and build identity. When CodeWorkerCommand is empty in library or
// test usage without an injected pool SpawnFn, SpawnFn stays nil so run_code is
// omitted rather than launching the host embedding binary. It reuses full
// pre-probed HostFacts when supplied and returns full probed facts (never a
// partial policy projection) so the session can seed sandboxHostFactsForEnv.
func ResolveWorkerPoolWithFacts(in PoolInputs) (pool *WorkerPool, owns bool, fullFacts *sandbox.HostFacts) {
	fullFacts = in.PreProbedFacts
	if in.PoolInherited {
		return in.Pool, false, fullFacts
	}
	if in.Pool != nil {
		return in.Pool, true, fullFacts
	}
	poolCfg := PoolConfig{Clock: in.Clock}
	if in.CodeMode && len(in.CodeWorkerCommand) > 0 {
		if pipeExec, ok := in.Env.(execenv.PipeArgvExecutor); ok {
			exePath := strings.TrimSpace(in.CodeWorkerCommand[0])
			if exePath != "" {
				facts, isFull := ResolveWorkerHostFacts(in)
				if isFull {
					fullCopy := facts
					fullFacts = &fullCopy
				}
				wrapper, err := sandbox.NewCodeWorkerWrapper(facts, exePath)
				if err == nil {
					argv := append([]string(nil), in.CodeWorkerCommand...)
					if len(argv) == 1 {
						argv = append(argv, "_code-worker")
					}
					scrubbedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
					poolCfg.SpawnFn = NewWorkerCommandSpawnFn(pipeExec, wrapper, argv, scrubbedEnv)
					poolCfg.BuildID = codemodewire.BuildIdentity(buildinfo.VersionLong(), exePath)
				}
			}
		}
	}
	return NewWorkerPool(poolCfg), true, fullFacts
}

// Runtime owns a Session's Code Mode worker pool reference, bounded outer tool
// result ring, generation-pinned workspace store and last committed generation
// state, escalation serialization mutex, cell sequence counter, and optional
// inline delegate host.
type Runtime struct {
	deps     Deps
	host     SessionHost
	pool     *WorkerPool
	ownsPool bool
	agents   AgentHost
	escMu    sync.Mutex // leaf exclusion: at most one pending escalation card per cell
	cellSeq  atomic.Uint64

	mu                     sync.Mutex // leaf lock: never calls back into host
	outerToolResultHistory ResultHistory
	workspace              *WorkspaceStore
	lastWorkspaceGenID     string
	lastWorkspaceManifest  string
}

// NewRuntime creates a Runtime bound to deps and host with the resolved worker
// pool.
func NewRuntime(deps Deps, host SessionHost, pool *WorkerPool, ownsPool bool) *Runtime {
	return &Runtime{
		deps:     deps,
		host:     host,
		pool:     pool,
		ownsPool: ownsPool,
	}
}

// SetAgentHost installs the optional inline-delegate host seam for agents.*.
func (r *Runtime) SetAgentHost(agents AgentHost) {
	if r == nil {
		return
	}
	r.agents = agents
}

// AgentHost returns the installed inline-delegate host seam, or nil.
func (r *Runtime) AgentHost() AgentHost {
	if r == nil {
		return nil
	}
	return r.agents
}

// Pool returns the session's root-tree code worker pool, or nil.
func (r *Runtime) Pool() *WorkerPool {
	if r == nil {
		return nil
	}
	return r.pool
}

// OwnsPool reports whether this runtime owns pool-wide shutdown.
func (r *Runtime) OwnsPool() bool {
	if r == nil {
		return false
	}
	return r.ownsPool
}

// HasSpawnFn reports whether a worker pool with a SpawnFn is configured.
func (r *Runtime) HasSpawnFn() bool {
	return r != nil && r.pool != nil && r.pool.HasSpawnFn()
}

// CanRunCode reports whether run_code is enabled AND backed by a configured
// worker spawn capability.
func (r *Runtime) CanRunCode() bool {
	if r == nil || r.host == nil || !r.deps.CodeModeEnabled || r.deps.DirectMode {
		return false
	}
	return r.pool != nil && r.pool.HasSpawnFn()
}

// ReserveDescendantSlot reserves a descendant code worker slot when a pool
// with SpawnFn is configured. When no worker spawn capability exists it returns
// (nil, true).
func (r *Runtime) ReserveDescendantSlot(childSessionID string) (func(), bool) {
	if r == nil || r.pool == nil || !r.pool.HasSpawnFn() {
		return nil, true
	}
	return r.pool.ReserveDescendantSlotFor(childSessionID)
}

// Close shuts down the root-owned code worker pool after descendant shutdown,
// or closes only this child session's warm worker in the shared root pool.
func (r *Runtime) Close() {
	if r == nil || r.pool == nil {
		return
	}
	if r.ownsPool {
		r.pool.Close()
		return
	}
	r.CloseSessionWorker()
}

// CloseSessionWorker closes only this session's warm worker in the pool.
func (r *Runtime) CloseSessionWorker() {
	if r == nil || r.pool == nil || r.host == nil {
		return
	}
	r.pool.CloseSessionWorker(r.deps.SessionID)
}

// TeardownCell tears down any unawaited inline delegates spawned by cellID.
func (r *Runtime) TeardownCell(ctx context.Context, cellID string) []string {
	if r == nil || r.agents == nil {
		return nil
	}
	return r.agents.TeardownCell(ctx, cellID)
}

// WorkspaceStore returns this session's generation-pinned code_workspace
// store, lazily rooted at host.SessionWorkDir() (or in-memory when empty).
func (r *Runtime) WorkspaceStore() *WorkspaceStore {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	ws := r.workspace
	r.mu.Unlock()
	if ws != nil {
		return ws
	}
	sessionDir := ""
	if r.host != nil {
		sessionDir = r.host.State().SessionWorkDir
	}
	created := NewWorkspaceStore(sessionDir)
	r.mu.Lock()
	if r.workspace == nil {
		r.workspace = created
	}
	ws = r.workspace
	r.mu.Unlock()
	return ws
}

// WorkspaceSnapshot returns the current workspace store pointer and last
// committed generation ID and manifest without triggering lazy creation.
func (r *Runtime) WorkspaceSnapshot() (ws *WorkspaceStore, lastGenID, lastManifest string) {
	if r == nil {
		return nil, "", ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workspace, r.lastWorkspaceGenID, r.lastWorkspaceManifest
}

// GoalWorkspaceSnapshot returns the workspace store pointer and last committed
// generation ID for goal progress tracking.
func (r *Runtime) GoalWorkspaceSnapshot() (*WorkspaceStore, string) {
	ws, lastGenID, _ := r.WorkspaceSnapshot()
	return ws, lastGenID
}

// ReconcileWorkspace records the last committed workspace metadata from a
// restored transcript and promotes head.json if it lags behind.
func (r *Runtime) ReconcileWorkspace(lastGenID, lastManifest string) error {
	if r == nil || lastGenID == "" {
		return nil
	}
	r.mu.Lock()
	r.lastWorkspaceGenID = lastGenID
	r.lastWorkspaceManifest = lastManifest
	r.mu.Unlock()

	ws := r.WorkspaceStore()
	curGenID, _, headErr := ws.LoadHead()
	if headErr == nil && curGenID == lastGenID {
		return nil
	}
	return ws.PromoteHead(lastGenID)
}

// RollbackWorkspace discards any staged workspace head and closes the warm
// session worker.
func (r *Runtime) RollbackWorkspace() {
	if r == nil {
		return
	}
	r.WorkspaceStore().ClearStagedHead()
	r.CloseSessionWorker()
}

// RecordCommittedWorkspace updates the last committed workspace generation ID
// and manifest from persisted code-call evidence. Safe to call while the
// session holds s.mu because r.mu is a leaf mutex.
func (r *Runtime) RecordCommittedWorkspace(codeCalls []schema.CodeCallEvidence) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cc := range codeCalls {
		if cc.WorkspaceGenID != "" {
			r.lastWorkspaceGenID = cc.WorkspaceGenID
			if cc.WorkspaceManifest != "" {
				r.lastWorkspaceManifest = cc.WorkspaceManifest
			}
		}
	}
}

// ClearResultHistory drops all retained outer tool result entries. Safe to
// call while the session holds s.mu because r.mu is a leaf mutex.
func (r *Runtime) ClearResultHistory() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.outerToolResultHistory.Clear()
	r.mu.Unlock()
}

// RecordOuterToolResult appends entry to the bounded outer tool result ring.
// Safe to call while the session holds s.mu because r.mu is a leaf mutex.
func (r *Runtime) RecordOuterToolResult(entry ResultEntry) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.outerToolResultHistory.Record(entry)
	r.mu.Unlock()
}

// EmitActivity forwards a live nested code-cell activity event to the host.
func (r *Runtime) EmitActivity(ev events.CodeCallActivityData) {
	if r == nil || r.deps.EmitActivity == nil {
		return
	}
	r.deps.EmitActivity(ev)
}

func (r *Runtime) notifyToolWatch(toolName, callID string, args json.RawMessage, output, errText string, toolState json.RawMessage) {
	if r == nil || r.deps.NotifyToolWatch == nil {
		return
	}
	r.deps.NotifyToolWatch(toolName, callID, args, output, errText, toolState)
}

func (r *Runtime) putArtifactBytes(data []byte) (string, error) {
	if r == nil || r.deps.Artifacts == nil {
		return "", errors.New("artifact store unavailable")
	}
	return r.deps.Artifacts.Put(data)
}

func (r *Runtime) retainToolArtifact(res *tool.ExecResult) string {
	if r == nil || r.deps.Artifacts == nil {
		return ""
	}
	return r.deps.Artifacts.RetainToolArtifact(res)
}

func (r *Runtime) transcriptSources() *transcripttool.Sources {
	if r == nil || r.deps.TranscriptSources == nil {
		return nil
	}
	return r.deps.TranscriptSources()
}

func (r *Runtime) completeSingleShot(ctx context.Context, req singlecall.Request) singlecall.Result {
	if r == nil || r.deps.CompleteSingleShot == nil {
		return singlecall.Result{Err: errors.New("single-shot completion unavailable")}
	}
	return r.deps.CompleteSingleShot(ctx, req)
}

func (r *Runtime) readBeforeWriteWarning(env execenv.ExecutionEnvironment, path string) string {
	if r.wasFileRead(env, path) || !env.FileExists(path) {
		return ""
	}
	return r.deps.ReadBeforeWriteWarningMsg
}

func (r *Runtime) wasFileRead(env execenv.ExecutionEnvironment, path string) bool {
	if r == nil || r.deps.Reads == nil {
		return false
	}
	return r.deps.Reads.WasRead(env, path)
}

func (r *Runtime) trackReadFile(path string) {
	if r != nil && r.deps.Reads != nil {
		r.deps.Reads.RecordRead(path)
	}
}

func (r *Runtime) trackFileChange(path string, deleted bool) {
	if r != nil && r.deps.Reads != nil {
		r.deps.Reads.RecordChange(path, deleted)
	}
}

func (r *Runtime) clearSubtreeReadState(env execenv.ExecutionEnvironment, path string) {
	if r != nil && r.deps.Reads != nil {
		r.deps.Reads.ClearSubtree(env, path)
	}
}

const codeModeOnlyWorkflowGuidance = `Multi-shard work: recon actual code/tests first and record the starting base SHA (git rev-parse HEAD); commit a boundary-only contract (verified existing public signatures, cross-shard data shapes, owned paths, invariants, test commands) before spawning worktree agents. Do not rewrite the user's task into root-authored pseudocode: include the relevant verbatim task requirements in every shard prompt and have shards verify their work against both the contract and the original prompt. Inline delegates are cell-scoped and never notify a later turn: run_code's cell timer pauses while agents.run, h.wait(), and agents.send await a delegate, so pass timeout_ms on the delegate operation itself (for h.wait(), in the agents.spawn(opts) call; agents.send takes it in opts) and integrate every shard before finishing. After merging and passing tests, run one fresh read-only analytical audit with agents.run({agent_type: "subagent", delegation_allowance: 0, tools: ["read_file", "grep", "glob", "run_code"], prompt: "<verbatim task requirements and the merged git diff <base>..HEAD audit request>"}) to check every requirement, edge case, exact literal, event ordering, and signature mismatch against the actual merged diff. Include shell in that tools list only when a confirmed enforcing read-only OS sandbox is active; otherwise omit it and pass the merged git diff in the prompt. The explorer role is a low-effort scout and must not be used for this requirement audit. Fix gaps and rerun the full suite. Never edit test expectations to match code.`

const (
	runCodeHybridDescription = `Run ES2020 async JS in a persistent QuickJS workspace (no TS/network; confined fs/fs.promises/path/Buffer/process globals/require/import; top-level await/return; structured-cloneable const/let/var survive restore/compaction; tools.*, artifacts.*, llm.query/llm.map, agents.run, agents.spawn, agents.send, phase, log, globalThis.image, globalThis.chunks, lines, grepLines, store/load, checkpoint, pipeline, scheduleDAG, parallel). Tools: await tools.shell({command,intent}) -> .output/.stdout; artifacts.last(tool?)/artifacts.list() or artifact:/job:/call:/"last". MCP tools (tools.<server>__<tool>) live here: tools.search(q) or tools.list().`

	runCodeOnlyDescription = `Run plain ES2020 async JS in a persistent QuickJS workspace (no TS or network; confined Node built-ins: fs.readFileSync/writeFileSync/appendFileSync/readdirSync/statSync/lstatSync/existsSync/mkdirSync/rmSync/unlinkSync/renameSync/realpathSync + fs.promises, path, Buffer, process, and require()/import() for 'fs'/'node:fs'/'fs/promises'/'path'/'buffer'/'process'; top-level await/return; structured-cloneable const/let/var values survive checkpoint restore & compaction, while functions/closures live only in the warm worker; never bind reserved globals: tools, artifacts, llm, agents, workspace, phase, communicate, console, store, load, exit; agents.run(opts)/agents.spawn(opts)/agents.send(id, msg) launch or resume inline delegates within the cell).
APIs (pass intent on nested calls; call phase(name) at stage boundaries):
- const r = await tools.shell({command,cwd?,mode?,timeout_ms?,intent}) -> {output,exit_code,truncated,job_id?,transcript_ref?,artifactRef?} with r.stdout aliasing r.output directly (buffered envs also populate stderr); when job-backed, pass r.transcript_ref ("job:<id>") to await artifacts.search(r.transcript_ref, pat) / artifacts.read(r.transcript_ref) or tools.read_transcript({transcript_ref})
- tools.read_file({file_path,offset?,limit?,intent}) -> returns {content,raw,truncated,artifactRef?} (result.raw strips line numbers)
- tools.apply_patch({patch,intent}) | tools.edit_file({file_path,edits:[{old_string,new_string,replace_all?}],intent}) | tools.write_file({file_path,content,intent}) (new files/short scripts; use String.raw for backslashes/\x00)
- tools.web_fetch({url,question,intent}) | tools.task_list({add?,update?,intent}) | tools.grep/glob/list_dir | await tools.search(q) -> [{name,summary,...}], describe(n), list(); invoke MCP/other tools as tools.<name>(args)
- artifacts.stat(ref) | artifacts.read(ref,{offsetBytes?,maxBytes?}) | artifacts.lines(ref,{startLine?,count?}) | artifacts.search(ref,pat,{offsetBytes?,limit?,ignoreCase?,contextLines?}) | artifacts.list({limit?}) | artifacts.last(tool?) — ref accepts artifact:<id>, job:<job_id>, call:<tool_call_id>, or "last"/"last:<tool>"; artifacts.last(tool?) and artifacts.list() are outer-call lookups (prior outer turns before switching modes or outer allowed tools), resolving to {bytes,callId,data,ref,tool,truncated} with .stdout aliasing .data for outer shell calls
- llm.query(prompt,{system?,model?,schema?,max_tokens?,repair?,intent?}) | llm.map(items,buildPrompt,{concurrency?,on_error?,...})
- agents.run(opts) awaits one delegate; const h = await agents.spawn(opts); await h.wait() in the same cell (spawn handles are cell-scoped; unawaited spawns are torn down at cell exit); agents.send(id,msg) resumes a settled delegate. Scope delegate checks to owned paths; run the full suite once in the root.
- helpers: phase, log, globalThis.image, sleep, setTimeout, globalThis.chunks, lines, grepLines, store/load, checkpoint, pipeline, scheduleDAG, parallel.
Reach for this on repeated loops (multi-step build/diff/verify harnesses, cross-file scans/rewrites, combinatoric checks) and keep parsed datasets in named top-level [workspace] variables across turns.` + " " + codeModeOnlyWorkflowGuidance
)

// DefRunCode builds the default (hybrid) tool definition for run_code.
func DefRunCode() llm.ToolDefinition {
	return DefRunCodeForMode(false)
}

// DefRunCodeForMode builds the mode-specific cached tool definition for
// run_code so guidance lives inside req.Tools rather than uncached launch
// instructions.
func DefRunCodeForMode(codeModeOnly bool) llm.ToolDefinition {
	desc := runCodeHybridDescription
	if codeModeOnly {
		desc = runCodeOnlyDescription
	}
	return llm.ToolDefinition{
		Name:        "run_code",
		Description: desc,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{
					"type":        "string",
					"description": "Plain async JS body (no TS annotations or code fences); use explicit return or text() for output.",
				},
				"timeout_ms": map[string]any{
					"type":        "integer",
					"description": "Optional execution timeout in milliseconds (default 300000, max 1800000).",
				},
				"max_output_tokens": map[string]any{
					"type":        "integer",
					"description": "Optional output projection budget in tokens (default 4000, max 16000).",
				},
			},
			"required": []any{"code"},
		},
	}
}

// RegisterTools registers run_code when the runtime has code mode enabled and
// a worker spawn function configured. Callers supply exec so outer call ID
// extraction stays in package agent.
func (r *Runtime) RegisterTools(reg *tool.Registry, exec func(ctx context.Context, args map[string]any) (any, error)) error {
	if !r.CanRunCode() {
		return nil
	}
	return reg.Register(tool.RegisteredTool{
		Definition: DefRunCode(),
		Limit:      schema.ToolOutputLimit{MaxChars: MaxCellOutputTokens * 4, Strategy: schema.TruncHeadTail},
		ReadOnly:   false,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return exec(ctx, args)
		},
	})
}

// ExecRunCode executes one run_code tool invocation against the session's
// persistent QuickJS worker pool.
func (r *Runtime) ExecRunCode(outerTurnCtx context.Context, outerCallID string, args map[string]any) (any, error) {
	if !r.CanRunCode() {
		return nil, errors.New("run_code is unavailable in this session")
	}
	state := r.host.State()
	if state.ToolHookStopped {
		return nil, errors.New("run_code fenced after a post-tool hook requested stop")
	}
	code, _ := args["code"].(string)
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("code must be a non-empty string")
	}
	timeoutMS := 0
	if v := tool.OptionalIntArg(args, "timeout_ms"); v != nil {
		timeoutMS = *v
	}
	maxOutputTokens := 0
	if v := tool.OptionalIntArg(args, "max_output_tokens"); v != nil {
		maxOutputTokens = *v
	}
	toolLimit := state.RunCodeLimit

	cellGen := r.cellSeq.Add(1)
	cellID := "cell_" + ulid.Make().String()

	ws := r.WorkspaceStore()
	lease, err := r.pool.AcquireWithInit(outerTurnCtx, r.deps.SessionID, func(initCtx context.Context) (InitOptions, error) {
		return BuildInitOptions(ws)
	})
	if err != nil {
		return nil, fmt.Errorf("acquire code worker: %w", err)
	}

	sched := &NestedCallScheduler{}
	host := r.NewBridgeHost(outerTurnCtx, outerCallID, cellID, sched)

	cellRes := ExecuteCell(outerTurnCtx, CellRequest{
		CellID:          cellID,
		OuterCallID:     outerCallID,
		CellGen:         cellGen,
		Code:            code,
		TimeoutMS:       timeoutMS,
		MaxOutputTokens: maxOutputTokens,
		OutputLimit:     toolLimit,
		Lease:           lease,
		Host:            host,
		Catalog:         r.BuildCatalog(),
		Workspace:       ws,
		Clock:           state.Clock,
	})

	tornDownAgents := r.TeardownCell(outerTurnCtx, cellID)
	if len(tornDownAgents) > 0 {
		notice := fmt.Sprintf("[torn_down_agents] stopped unawaited agents.spawn handle(s) on cell exit: %s (await handle.wait() inside the same cell or use agents.run(); resume settled delegates via agents.send(id, msg); inline delegates never notify a later turn, so inspect worktrees and restart unfinished shards in a new cell before finishing)", strings.Join(tornDownAgents, ", "))
		for _, out := range []*string{&cellRes.Output, &cellRes.FullOutput} {
			if *out != "" && !strings.HasSuffix(*out, "\n") {
				*out += "\n"
			}
			*out += notice
		}
	}

	if cellRes.DiscardWorker {
		lease.Discard()
	} else {
		lease.Release()
	}

	ev := cellRes.Evidence.Clone()
	outerRes := tool.ExecResult{
		ToolName:                 "run_code",
		CallID:                   outerCallID,
		Output:                   cellRes.Output,
		FullOutput:               cellRes.FullOutput,
		RecoverableOutput:        cellRes.FullOutput,
		Truncated:                cellRes.Truncated,
		TruncatedBy:              cellRes.TruncatedBy,
		PreRetainedArtifactRef:   cellRes.RetainedArtifactRef,
		ArtifactRetentionHandled: cellRes.RetainedArtifactRef != "" || cellRes.RetentionFailed,
		IsError:                  !cellRes.OK,
		DurationMS:               cellRes.DurationMS,
		CodeCallEvidence:         &ev,
	}

	if cellRes.ForwardedMedia != nil {
		ApplyForwardedMedia(&outerRes, cellRes.ForwardedMedia)
	}
	if cellRes.OK && !cellRes.Truncated && len(cellRes.SettledJobs) > 0 {
		RecordMatchedSettledJobs(&outerRes, cellRes.Output, cellRes.WorkspaceManifest, cellRes.SettledJobs)
	}
	return outerRes, nil
}

// BuildCatalog builds the run_code tool catalog from the host's current
// registered tools.
func (r *Runtime) BuildCatalog() *Catalog {
	if r == nil || r.host == nil {
		return NewCatalog(nil)
	}
	snap := r.host.Catalog()
	if len(snap.Tools) == 0 {
		return NewCatalog(nil)
	}
	resultTool := r.deps.ResultToolName
	entries := make([]CatalogEntry, 0, len(snap.Tools))
	for _, info := range snap.Tools {
		canonical := info.CanonicalName
		if IsForbiddenTool(canonical, resultTool) {
			continue
		}
		wireName := toolcatalog.ProviderName(canonical, snap.NameMap)
		params := info.Definition.Parameters
		if canonical == "shell" && params != nil {
			params = withCodeModeShellTimeoutParam(params)
		}
		summary := info.Definition.Description
		if canonical == "shell" {
			// The registry's shell seed carries the direct read_transcript
			// recipe, which run_code's bridge does not serve; the catalog
			// describes shell as a cell calls it, so it routes the reader
			// through the bridge (or states the bare fact with no reader).
			summary = snap.ShellNestedDescription
		}
		entries = append(entries, CatalogEntry{
			CanonicalName:  canonical,
			WireName:       wireName,
			NormalizedName: NormalizeToolName(wireName),
			Namespace:      snap.MCPNamespaces[canonical],
			Summary:        summary,
			ReadOnly:       info.ReadOnly,
			Parameters:     params,
		})
	}
	return NewCatalog(entries)
}

// AttachArtifactRefToStructuredValue returns val with artifactRef set when
// val is a map lacking an existing artifactRef.
func AttachArtifactRefToStructuredValue(val any, artifactRef string) any {
	if artifactRef == "" || val == nil {
		return val
	}
	m, ok := val.(map[string]any)
	if !ok {
		return val
	}
	if existing, ok := m["artifactRef"].(string); ok && existing != "" {
		return val
	}
	cloned := maps.Clone(m)
	cloned["artifactRef"] = artifactRef
	return cloned
}

func withCodeModeShellTimeoutParam(params map[string]any) map[string]any {
	cloned := maps.Clone(params)
	props, ok := params["properties"].(map[string]any)
	if !ok {
		return cloned
	}
	clonedProps := maps.Clone(props)
	clonedProps["timeout_ms"] = map[string]any{
		"type":        "integer",
		"description": "Optional per-command timeout in milliseconds (foreground/background only, incompatible with mode \"detached\"; extends default cell timeout up to 1800000 when outer run_code timeout_ms is omitted).",
	}
	cloned["properties"] = clonedProps
	return cloned
}

package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/llm"
)

const (
	defaultArtifactReadBytes = 256 << 10
	// maxArtifactReadBytes caps one artifacts.read page at 512 KiB so even worst-case
	// 6x JSON escaping (\u003c on every byte) stays at 3 MiB, safely under the 4 MiB
	// bridge wire frame cap without a separate JSON page-fitting binary search.
	maxArtifactReadBytes         = 512 << 10
	defaultArtifactLineCount     = 500
	maxArtifactLineCount         = 5000
	maxArtifactLineBytes         = 512 << 10
	maxArtifactLinesEncodedBytes = 2 << 20
)

// codeAgentHost is the optional inline-delegate host seam populated by
// delegate_inline.go. When nil, agents.* calls return codemode.ErrAgentsUnavailable.
type codeAgentHost interface {
	Run(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error)
	Spawn(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error)
	Send(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error)
	Wait(ctx context.Context, id string) (codemode.BridgeAgentResult, error)
	Stop(ctx context.Context, id string) (any, error)
	TeardownCell(ctx context.Context, cellID string) []string
}

var probeCodeWorkerHost = func() sandbox.HostFacts {
	// The wrapper needs only the backend's facts, so the probe
	// runs without resolving the login shell's PATH.
	return sandbox.RealProber{}.Probe()
}

// codeWorkerFactsFromPolicy extracts the minimal HostFacts required by
// sandbox.NewCodeWorkerWrapper from an already-resolved enforcing policy,
// avoiding a duplicate RealProber.Probe() during session startup.
func codeWorkerFactsFromPolicy(rp *sandbox.ResolvedPolicy) (sandbox.HostFacts, bool) {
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

func probeSandboxHostForEnv(env execenv.ExecutionEnvironment) sandbox.HostFacts {
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok && local.LoginPATH != "" {
		return sandbox.RealProber{CommandPATH: local.LoginPATH}.Probe()
	}
	return probeCodeWorkerHost()
}

func resolveCodeWorkerHostFacts(cfg SessionConfig, env execenv.ExecutionEnvironment, preProbed *sandbox.HostFacts) (sandbox.HostFacts, bool) {
	if preProbed != nil {
		return *preProbed, true
	}
	if cfg.testOnly.sandboxProber != nil {
		return cfg.testOnly.sandboxProber.Probe(), true
	}
	if facts, ok := probedSandboxHostFacts(cfg.LifetimeContext); ok {
		return facts, true
	}
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok {
		if facts, ok := codeWorkerFactsFromPolicy(le.Sandbox); ok {
			return facts, false
		}
	}
	return probeSandboxHostForEnv(env), true
}

// resolveCodeWorkerPool resolves the shared root-tree code worker pool for a
// session and reports whether this session owns pool-wide teardown.
//
// When cfg.CodeMode is enabled and cfg.CodeWorkerCommand is configured (and no
// pool was supplied or inherited), it wires a real SpawnFn wrapped in
// sandbox.NewCodeWorkerWrapper over execenv.PipeArgvExecutor with a scrubbed
// environment and build identity. When CodeWorkerCommand is empty in library or
// test usage without an injected pool SpawnFn, SpawnFn stays nil so run_code is
// omitted rather than launching the host embedding binary.
func resolveCodeWorkerPool(cfg SessionConfig, env execenv.ExecutionEnvironment) (pool *codemode.WorkerPool, owns bool) {
	pool, owns, _ = resolveCodeWorkerPoolWithFacts(cfg, env, nil)
	return pool, owns
}

// resolveCodeWorkerPoolWithFacts is resolveCodeWorkerPool that reuses full
// pre-probed HostFacts when supplied and returns full probed facts (never a
// partial policy projection) so the session can seed sandboxHostFactsForEnv.
func resolveCodeWorkerPoolWithFacts(cfg SessionConfig, env execenv.ExecutionEnvironment, preProbed *sandbox.HostFacts) (pool *codemode.WorkerPool, owns bool, fullFacts *sandbox.HostFacts) {
	fullFacts = preProbed
	if cfg.codeWorkerPoolInherited {
		return cfg.codeWorkerPool, false, fullFacts
	}
	if cfg.codeWorkerPool != nil {
		return cfg.codeWorkerPool, true, fullFacts
	}
	poolCfg := codemode.PoolConfig{Clock: cfg.clock}
	if cfg.CodeMode && len(cfg.CodeWorkerCommand) > 0 {
		if pipeExec, ok := env.(execenv.PipeArgvExecutor); ok {
			exePath := strings.TrimSpace(cfg.CodeWorkerCommand[0])
			if exePath != "" {
				facts, isFull := resolveCodeWorkerHostFacts(cfg, env, preProbed)
				if isFull {
					fullCopy := facts
					fullFacts = &fullCopy
				}
				wrapper, err := sandbox.NewCodeWorkerWrapper(facts, exePath)
				if err == nil {
					argv := append([]string(nil), cfg.CodeWorkerCommand...)
					if len(argv) == 1 {
						argv = append(argv, "_code-worker")
					}
					scrubbedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
					poolCfg.SpawnFn = codemode.NewWorkerCommandSpawnFn(pipeExec, wrapper, argv, scrubbedEnv)
					poolCfg.BuildID = codemodewire.BuildIdentity(buildinfo.VersionLong(), exePath)
				}
			}
		}
	}
	return codemode.NewWorkerPool(poolCfg), true, fullFacts
}

// canRunCode reports whether run_code is enabled AND backed by a configured
// worker spawn capability.
func (s *Session) canRunCode() bool {
	if s == nil || !s.cfg.CodeMode || s.effectiveToolMode() == ToolModeDirect {
		return false
	}
	return s.codeWorkerPool != nil && s.codeWorkerPool.HasSpawnFn()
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

// defRunCode builds the default (hybrid) tool definition for run_code.
func defRunCode() llm.ToolDefinition {
	return defRunCodeForMode(false)
}

// defRunCodeForMode builds the mode-specific cached tool definition for
// run_code so guidance lives inside req.Tools rather than uncached launch
// instructions.
func defRunCodeForMode(codeModeOnly bool) llm.ToolDefinition {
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

func registerCodeModeTools(reg *tool.Registry, s *Session) error {
	if !s.canRunCode() {
		return nil
	}
	return reg.Register(tool.RegisteredTool{
		Definition: defRunCode(),
		Limit:      schema.ToolOutputLimit{MaxChars: codemode.MaxCellOutputTokens * 4, Strategy: schema.TruncHeadTail},
		ReadOnly:   false,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.execRunCode(ctx, args)
		},
	})
}

func (s *Session) execRunCode(outerTurnCtx context.Context, args map[string]any) (any, error) {
	if !s.canRunCode() {
		return nil, errors.New("run_code is unavailable in this session")
	}
	if s.isToolHookStopped() {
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
	var toolLimit schema.ToolOutputLimit
	if rt := s.reg.Get("run_code"); rt != nil {
		toolLimit = rt.Limit
	}

	outerCallID, _ := outerTurnCtx.Value(ctxToolCallID).(string)
	cellGen := s.codeCellSeq.Add(1)
	cellID := "cell_" + ulid.Make().String()

	ws := s.codeWorkspaceStore()
	lease, err := s.codeWorkerPool.AcquireWithInit(outerTurnCtx, s.id, func(initCtx context.Context) (codemode.InitOptions, error) {
		return codemode.BuildInitOptions(ws)
	})
	if err != nil {
		return nil, fmt.Errorf("acquire code worker: %w", err)
	}

	sched := &nestedCallScheduler{}
	host := s.newCodeBridgeHost(outerTurnCtx, outerCallID, cellID, sched)

	cellRes := codemode.ExecuteCell(outerTurnCtx, codemode.CellRequest{
		CellID:          cellID,
		OuterCallID:     outerCallID,
		CellGen:         cellGen,
		Code:            code,
		TimeoutMS:       timeoutMS,
		MaxOutputTokens: maxOutputTokens,
		OutputLimit:     toolLimit,
		Lease:           lease,
		Host:            host,
		Catalog:         s.buildCodeCatalog(),
		Workspace:       ws,
		Clock:           s.sclock(),
	})

	var tornDownAgents []string
	if s.codeAgents != nil {
		tornDownAgents = s.codeAgents.TeardownCell(outerTurnCtx, cellID)
	}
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
		applyForwardedMedia(&outerRes, cellRes.ForwardedMedia)
	}
	if cellRes.OK && !cellRes.Truncated && len(cellRes.SettledJobs) > 0 {
		if matched := matchedStructuredSettledJobs(cellRes.Output, cellRes.WorkspaceManifest, cellRes.SettledJobs); len(matched) > 0 {
			attachCodeSettledJobs(&outerRes, matched)
		}
	}
	return outerRes, nil
}

func (s *Session) buildCodeCatalog() *codemode.Catalog {
	if s == nil || s.reg == nil {
		return codemode.NewCatalog(nil)
	}
	var nameMap map[string]string
	if prof := s.currentProfile(); prof != nil {
		nameMap = prof.ToolNameMap()
	}
	resultTool := s.resultToolName()
	mcpNamespaces := s.mcpToolNamespaces()
	names := s.reg.Names()
	entries := make([]codemode.CatalogEntry, 0, len(names))
	for _, canonical := range names {
		regTool := s.reg.Get(canonical)
		if regTool == nil || isCodeForbiddenTool(canonical, resultTool) {
			continue
		}
		wireName := toolcatalog.ProviderName(canonical, nameMap)
		params := regTool.Definition.Parameters
		if canonical == "shell" && params != nil {
			params = withCodeModeShellTimeoutParam(params)
		}
		summary := regTool.Definition.Description
		if canonical == "shell" {
			// The registry's shell seed carries the direct read_transcript
			// recipe, which run_code's bridge does not serve; the catalog
			// describes shell as a cell calls it, so it routes the reader
			// through the bridge (or states the bare fact with no reader).
			summary = tool.DefShellNestedReader(detachSupportedBy(s.env), s.canInstructTool("read_transcript")).Description
		}
		entries = append(entries, codemode.CatalogEntry{
			CanonicalName:  canonical,
			WireName:       wireName,
			NormalizedName: codemode.NormalizeToolName(wireName),
			Namespace:      mcpNamespaces[canonical],
			Summary:        summary,
			ReadOnly:       regTool.ReadOnly,
			Parameters:     params,
		})
	}
	return codemode.NewCatalog(entries)
}

func (s *Session) mcpToolNamespaces() map[string]string {
	out := map[string]string{}
	if s == nil {
		return out
	}
	if s.mcpMgr != nil {
		for _, srv := range detailedStatusMCPServers(s) {
			for _, toolName := range srv.Tools {
				if srv.Name != "" {
					out[toolName] = srv.Name
				}
			}
		}
	}
	s.mu.Lock()
	mcpTools := append([]llm.ToolDefinition(nil), s.mcpTools...)
	s.mu.Unlock()
	for _, td := range mcpTools {
		if out[td.Name] != "" {
			continue
		}
		if prefix, rest, ok := strings.Cut(td.Name, "__"); ok && prefix != "" {
			if prefix == "mcp" {
				if srv, _, ok2 := strings.Cut(rest, "__"); ok2 && srv != "" {
					out[td.Name] = srv
					continue
				}
			}
			out[td.Name] = prefix
		}
	}
	return out
}

func attachArtifactRefToStructuredValue(val any, artifactRef string) any {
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

type sessionCodeBridgeHost struct {
	session      *Session
	outerTurnCtx context.Context
	outerCallID  string
	cellID       string
	scheduler    *nestedCallScheduler
}

func (s *Session) newCodeBridgeHost(outerTurnCtx context.Context, outerCallID, cellID string, sched *nestedCallScheduler) *sessionCodeBridgeHost {
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if sched == nil {
		sched = &nestedCallScheduler{}
	}
	return &sessionCodeBridgeHost{
		session:      s,
		outerTurnCtx: outerTurnCtx,
		outerCallID:  outerCallID,
		cellID:       cellID,
		scheduler:    sched,
	}
}

func (h *sessionCodeBridgeHost) outerCtx() context.Context {
	if h != nil && h.outerTurnCtx != nil {
		return h.outerTurnCtx
	}
	return context.Background()
}

// checkCellFence enforces post-tool hook stops (when checkHookStop is true),
// session-close / outer-turn cancellation, and per-call context cancellation.
func (h *sessionCodeBridgeHost) checkCellFence(ctx context.Context, checkHookStop bool) (hookStopped bool, cancelErr error) {
	if checkHookStop && h.session.isToolHookStopped() {
		return true, nil
	}
	if err := h.session.abortIfClosing(h.outerCtx()); err != nil {
		return false, err
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return false, nil
}

// EnqueueTool reserves a FIFO slot in the cell's nestedCallScheduler
// synchronously upon host_call arrival so concurrent Promise.all tool calls
// preserve arrival-ordered read-after-write barriers regardless of Go goroutine
// scheduling order.
func (h *sessionCodeBridgeHost) EnqueueTool(name string) any {
	if h == nil || h.session == nil || h.scheduler == nil || h.session.reg == nil {
		return nil
	}
	canonical := h.session.canonicalToolName(name)
	registered := h.session.reg.Get(canonical)
	if registered == nil || isCodeForbiddenTool(canonical, h.session.resultToolName()) {
		return nil
	}
	return h.scheduler.Enqueue(registered.ReadOnly)
}

func (h *sessionCodeBridgeHost) ExecTool(ctx context.Context, req codemode.BridgeToolRequest) codemode.BridgeToolResult {
	ticket, _ := req.OrderTicket.(*nestedCallTicket)
	out := h.session.execNestedTool(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req.PauseTimer, NestedToolRequest{
		CallID:        req.CallID,
		Tool:          req.Name,
		Args:          req.Args,
		Phase:         req.Phase,
		Scheduler:     h.scheduler,
		Ticket:        ticket,
		ExtendTimeout: req.ExtendTimeout,
		OnHookStop:    req.OnHookStop,
	})
	res := codemode.BridgeToolResult{
		OK:              out.OK,
		ErrorCode:       out.ErrorCode,
		ErrorMessage:    out.ErrorMessage,
		StructuredError: out.Result.StructuredValue,
		ArtifactRef:     out.ArtifactRef,
		BreakerHint:     out.Result.BreakerHint,
		SettledJob:      out.SettledJob,
		LaunchedHandle:  out.LaunchedHandle,
		Media:           out.Media,
		HookStopped:     out.HookStopped,
		HookStopReason:  out.HookStopReason,
		Record:          out.Record,
	}
	if out.OK {
		if out.Result.StructuredValue != nil {
			res.Value = attachArtifactRefToStructuredValue(out.Result.StructuredValue, out.ArtifactRef)
		} else {
			envelope := map[string]any{
				"text":      out.Result.Output,
				"truncated": out.Result.Truncated,
			}
			if out.ArtifactRef != "" {
				envelope["artifactRef"] = out.ArtifactRef
			}
			res.Value = envelope
		}
	}
	return res
}

// ArtifactOp executes artifacts.stat/read/lines/search/list/last routed through
// shared read_transcript admission (registry presence, PreToolUse/PostToolUse
// hooks under canonical tool name "read_transcript", and ref validation) so
// policies denying or rewriting read_transcript apply identically.
func (h *sessionCodeBridgeHost) ArtifactOp(ctx context.Context, req codemode.BridgeArtifactRequest) (any, error) {
	ticket, _ := req.OrderTicket.(*nestedCallTicket)
	s := h.session
	if s == nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrRejected, Message: "session unavailable"}
	}
	checkFences := func() error {
		hookStopped, cancelErr := h.checkCellFence(ctx, true)
		if hookStopped {
			return &codemode.ArtifactHostError{Code: codeErrHookStopped, Message: "artifact read fenced after post-tool hook requested stop"}
		}
		if cancelErr != nil {
			return &codemode.ArtifactHostError{Code: codeErrCanceled, Message: cancelErr.Error()}
		}
		return nil
	}
	if err := checkFences(); err != nil {
		return nil, err
	}
	if s.reg == nil || s.reg.Get("read_transcript") == nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrRejected, Message: "read_transcript is not authorized in this session"}
	}
	if ticket != nil {
		if err := ticket.Await(ctx); err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
		}
	} else if h.scheduler != nil {
		releaseSched, err := h.scheduler.Admit(ctx, true)
		if err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
		}
		defer releaseSched()
	}
	// Re-check fences after waiting in the FIFO scheduler.
	if err := checkFences(); err != nil {
		return nil, err
	}
	if err := s.admitToolExecution(h.outerCtx()); err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}

	req.Ref = strings.TrimSpace(req.Ref)
	if req.Op != "list" && req.Op != "last" {
		req.Ref = normalizeArtifactsRef(req.Ref)
	}

	innerCallID := strings.TrimSpace(req.CallID)
	if innerCallID == "" {
		innerCallID = "code-" + ulid.Make().String()
	}
	if req.Op == "search" && req.IgnoreCase && req.Pattern != "" {
		req.Pattern = "(?i)" + req.Pattern
		req.IgnoreCase = false
	}
	dispatchCtx := nestedDispatchContext(ctx, h.outerTurnCtx, h.outerCallID, innerCallID)
	var preResolved *codemode.ResultEntry
	var backingRef string
	var resolveErr error
	if req.Op == "last" || (req.Op != "list" && isSelectorArtifactsRef(req.Ref)) {
		preResolved, backingRef, resolveErr = s.resolveSelectorForArtifactOp(req.Op, req.Ref)
	}

	hookArgs := map[string]any{}
	initialHookRef := ""
	switch {
	case req.Op == "list":
	case preResolved != nil:
		if backingRef != "" {
			initialHookRef = backingRef
		} else {
			initialHookRef = "call:" + preResolved.CallID
		}
		hookArgs["transcript_ref"] = initialHookRef
	case req.Op == "last":
		if req.Ref != "" {
			hookArgs["tool"] = req.Ref
		}
	default:
		initialHookRef = req.Ref
		hookArgs["transcript_ref"] = req.Ref
	}
	if (req.Op == "read" || req.Op == "search") && (req.OffsetSet || req.OffsetBytes > 0) {
		hookArgs["offset_bytes"] = req.OffsetBytes
	}
	if req.Op == "search" {
		hookArgs["output_match"] = req.Pattern
		if req.ContextLines > 0 {
			hookArgs["context_lines"] = req.ContextLines
		}
	}
	rawArgs, _ := json.Marshal(hookArgs)
	call := llm.ToolCallData{ID: innerCallID, Name: "read_transcript", Type: "function", Arguments: rawArgs}
	if early, changed := s.runPreToolHooks(dispatchCtx, &call, toolexec.PrepareResult{Call: call}); early != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrRejected, Message: early.Output}
	} else if changed {
		if resolveErr != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: "invalid_request: PreToolUse updatedInput cannot rewrite an unresolved selector"}
		}
		var backingPtr *string
		if preResolved != nil {
			backingPtr = &backingRef
		}
		if err := applyArtifactHookUpdatedInput(&req, backingPtr, initialHookRef, call.Arguments); err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: err.Error()}
		}
	}
	if err := checkFences(); err != nil {
		return nil, err
	}
	if resolveErr != nil {
		return nil, resolveErr
	}
	if req.Op != "list" && preResolved == nil && !isConcreteArtifactsRef(req.Ref) {
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: `invalid_request: artifact ref must be a valid artifact:<id>, job:<job_id>, call:<tool_call_id>, or "last"/"last:<tool>"`}
	}
	ref := req.Ref

	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: innerCallID,
		CellID:      h.cellID,
		Kind:        "tool",
		Name:        "read_transcript",
		Intent:      "artifacts." + req.Op + " " + ref,
		Phase:       req.Phase,
		Status:      "started",
	})

	startTime := s.sclock().Now()
	val, opErr := s.execArtifactReadOp(ctx, ref, req, preResolved, backingRef)
	durMS := max(s.sclock().Now().Sub(startTime).Milliseconds(), 0)

	var encodedOut string
	if opErr == nil {
		if encoded, err := json.Marshal(val); err == nil {
			encodedOut = string(encoded)
		}
	}
	var hostErr *codemode.ArtifactHostError
	isValidationErr := errors.As(opErr, &hostErr) && hostErr.Code == codeErrValidation
	if !isValidationErr && s.hookRunner != nil && (s.hookRunner.Has(plugin.HookPostToolUse) || s.hookRunner.Has(plugin.HookPostToolUseFailure)) {
		execRes := tool.ExecResult{
			ToolName:   "read_transcript",
			CallID:     innerCallID,
			DurationMS: durMS,
			IsError:    opErr != nil,
		}
		if opErr != nil {
			execRes.Output = opErr.Error()
			execRes.FullOutput = opErr.Error()
			execRes.Err = opErr
		} else if encodedOut != "" {
			execRes.Output = encodedOut
			execRes.FullOutput = encodedOut
		}

		earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, execRes)
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		if earlyPost != nil && opErr == nil {
			opErr = &codemode.ArtifactHostError{Code: codeErrRejected, Message: earlyPost.Output}
		}
	}

	endStatus := "completed"
	endErr := ""
	if opErr != nil {
		endStatus = "error"
		endErr = opErr.Error()
	}
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: innerCallID,
		CellID:      h.cellID,
		Kind:        "tool",
		Name:        "read_transcript",
		Intent:      "artifacts." + req.Op + " " + ref,
		Phase:       req.Phase,
		Status:      endStatus,
		DurationMS:  durMS,
		Error:       endErr,
	})
	s.notifyNestedToolWatch("read_transcript", innerCallID, call.Arguments, encodedOut, endErr, nil)

	if opErr != nil {
		return nil, opErr
	}
	return val, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

type ctxReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (cr ctxReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.ReadAt(p, off)
}

type ctxSearchSource struct {
	ctx context.Context
	src retainedoutput.SearchSource
}

func (s ctxSearchSource) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	if err := s.ctx.Err(); err != nil {
		return jobstore.OutputWindowSnapshot{}, err
	}
	return s.src.ReadWindow(offset, maxBytes)
}

func artifactReadHostError(err error) *codemode.ArtifactHostError {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}
	return &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
}

func readArtifactUTF8SafePage(ctx context.Context, reader io.ReaderAt, retainedStart, total, offset int64, maxBytes int) (retainedoutput.Page, error) {
	ra := ctxReaderAt{ctx: ctx, r: reader}
	page, err := retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, maxBytes)
	if err != nil {
		return retainedoutput.Page{}, artifactReadHostError(err)
	}
	// When paging across a valid UTF-8 stream (not at EOF), trim a split
	// trailing multibyte rune so consecutive UTF-8 pages concatenate cleanly;
	// mid-rune starts or binary bytes stay lossless base64 from retainedoutput.ReadPage.
	if page.Encoding == "base64" && page.Continuation != nil {
		if raw, decErr := base64.StdEncoding.DecodeString(page.Data); decErr == nil && len(raw) > 0 {
			trimmed := runetrim.TrimTrailingPartial(raw)
			switch {
			case len(trimmed) > 0 && len(trimmed) < len(raw) && utf8.Valid(trimmed):
				page, err = retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, len(trimmed))
				if err != nil {
					return retainedoutput.Page{}, artifactReadHostError(err)
				}
			case len(trimmed) == 0 && !utf8.FullRune(raw):
				// Tiny maxBytes smaller than one leading multibyte rune: expand up to UTFMax
				// so UTF-8 paging still advances by one complete character.
				if runePage, rErr := retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, utf8.UTFMax); rErr == nil {
					var runeRaw []byte
					if runePage.Encoding == "utf8" {
						runeRaw = []byte(runePage.Data)
					} else if d, dErr := base64.StdEncoding.DecodeString(runePage.Data); dErr == nil {
						runeRaw = d
					}
					if _, sz := utf8.DecodeRune(runeRaw); sz > 0 && utf8.Valid(runeRaw[:sz]) {
						if exact, eErr := retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, sz); eErr == nil {
							page = exact
						}
					}
				}
			}
		}
	}
	return page, nil
}

func formatArtifactReadResult(page retainedoutput.Page) map[string]any {
	res := map[string]any{
		"data":        page.Data,
		"encoding":    page.Encoding,
		"offsetBytes": page.OffsetBytes,
		"bytesRead":   int(page.BytesReturned),
		"totalBytes":  page.TotalBytes,
		"eof":         page.Continuation == nil,
	}
	if page.Continuation != nil {
		res["continuation"] = map[string]any{
			"offsetBytes": page.Continuation.OffsetBytes,
		}
	}
	return res
}

func formatArtifactSearchResult(env retainedoutput.SearchEnvelope, baseLine int) map[string]any {
	matches := make([]artifactSearchMatch, 0, len(env.Matches))
	for _, m := range env.Matches {
		matches = append(matches, artifactSearchMatch{
			Line:       baseLine + 1 + m.LineOffset,
			ByteOffset: m.LineStartByte,
			Text:       m.Line,
			Before:     m.Before,
			After:      m.After,
		})
	}
	truncated := !env.SearchComplete || len(env.SkippedOversized) > 0
	res := map[string]any{
		"matches":   matches,
		"truncated": truncated,
	}
	if env.Continuation != nil {
		res["continuation"] = map[string]any{
			"offsetBytes": env.Continuation.OffsetBytes,
		}
	}
	if len(env.SkippedOversized) > 0 {
		skipped := make([]map[string]any, 0, len(env.SkippedOversized))
		for _, sk := range env.SkippedOversized {
			skipped = append(skipped, map[string]any{
				"startByte": sk.StartByte,
				"endByte":   sk.EndByte,
			})
		}
		res["skippedOversized"] = skipped
		res["hint"] = "oversized line(s) were skipped; use artifacts.read(ref, { offsetBytes, maxBytes }) to inspect those byte ranges"
	}
	return res
}

func (s *Session) openResolvedArtifactsSource(deps *transcripttool.Sources, preResolved *codemode.ResultEntry, effectiveRef string) (artifactsSource, int64, error) {
	if effectiveRef == "" && preResolved != nil {
		return closeWrapReaderAt{strings.NewReader(preResolved.Output)}, int64(len(preResolved.Output)), nil
	}
	return s.openArtifactsReader(deps, effectiveRef)
}

func (s *Session) readResolvedArtifactPage(
	ctx context.Context,
	deps *transcripttool.Sources,
	preResolved *codemode.ResultEntry,
	effectiveRef string,
	req codemode.BridgeArtifactRequest,
	maxBytes int,
) (retainedoutput.Page, int64, error) {
	if isCanonicalJobRef(effectiveRef) {
		jobID, target, meta, err := s.openJobRetainedTarget(deps, effectiveRef)
		if err != nil {
			return retainedoutput.Page{}, 0, err
		}
		offset, err := resolveJobLifetimeOffset(jobID, meta, req)
		if err != nil {
			return retainedoutput.Page{}, 0, err
		}
		snapshot, err := (ctxSearchSource{ctx: ctx, src: target}).ReadWindow(offset, max(maxBytes, utf8.UTFMax))
		if err != nil {
			return retainedoutput.Page{}, 0, artifactReadHostError(err)
		}
		page, err := readArtifactUTF8SafePage(ctx, bytes.NewReader(snapshot.Content), snapshot.Start, snapshot.TotalBytes, offset, maxBytes)
		if err != nil {
			return retainedoutput.Page{}, 0, err
		}
		return page, snapshot.TotalBytes, nil
	}
	reader, total, err := s.openResolvedArtifactsSource(deps, preResolved, effectiveRef)
	if err != nil {
		return retainedoutput.Page{}, 0, err
	}
	defer func() { _ = reader.Close() }()
	offset := req.OffsetBytes
	if offset < 0 || offset > total {
		return retainedoutput.Page{}, 0, &codemode.ArtifactHostError{
			Code:    codeErrValidation,
			Message: fmt.Sprintf("invalid_request: offsetBytes %d out of range [0,%d]", offset, total),
		}
	}
	page, err := readArtifactUTF8SafePage(ctx, reader, 0, total, offset, maxBytes)
	if err != nil {
		return retainedoutput.Page{}, 0, err
	}
	return page, total, nil
}

func (s *Session) searchResolvedArtifact(
	ctx context.Context,
	deps *transcripttool.Sources,
	preResolved *codemode.ResultEntry,
	effectiveRef string,
	req codemode.BridgeArtifactRequest,
) (map[string]any, error) {
	if req.Pattern == "" {
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: "invalid_request: pattern is required"}
	}
	pat := req.Pattern
	if req.IgnoreCase {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: fmt.Sprintf("invalid_request: invalid RE2 pattern: %v", err)}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = retainedoutput.MaxMatches
	}
	if limit > retainedoutput.MaxMatches {
		limit = retainedoutput.MaxMatches
	}
	ctxLines := min(max(req.ContextLines, 0), 10)

	var (
		src         retainedoutput.SearchSource
		startOff    int64
		skipPartial bool
		deferEOF    bool
		baseLine    int
	)
	if isCanonicalJobRef(effectiveRef) {
		jobID, target, meta, err := s.openJobRetainedTarget(deps, effectiveRef)
		if err != nil {
			return nil, err
		}
		startOff, err = resolveJobLifetimeOffset(jobID, meta, req)
		if err != nil {
			return nil, err
		}
		if startOff > meta.RetainedStart {
			rAt := &jobRetainedReaderAt{source: target, base: meta.RetainedStart, total: meta.TotalBytes}
			baseLine, err = countNewlinesBefore(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(rAt, 0, startOff-meta.RetainedStart)})
			if err != nil {
				return nil, artifactReadHostError(err)
			}
		}
		src = target
		skipPartial = meta.RetainedStartPartial && startOff == meta.RetainedStart
		deferEOF = target.Record != nil && !target.Record.Status.IsTerminal()
	} else {
		reader, total, err := s.openResolvedArtifactsSource(deps, preResolved, effectiveRef)
		if err != nil {
			return nil, err
		}
		defer func() { _ = reader.Close() }()
		if req.OffsetBytes < 0 || req.OffsetBytes > total {
			return nil, &codemode.ArtifactHostError{
				Code:    codeErrValidation,
				Message: fmt.Sprintf("invalid_request: offsetBytes %d out of range [0,%d]", req.OffsetBytes, total),
			}
		}
		startOff = req.OffsetBytes
		if startOff > 0 {
			baseLine, err = countNewlinesBefore(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(reader, 0, startOff)})
			if err != nil {
				return nil, artifactReadHostError(err)
			}
		}
		src = transcripttool.ArtifactSearchSource{Reader: reader, Total: total}
	}

	env, err := retainedoutput.Search(
		ctxSearchSource{ctx: ctx, src: src},
		retainedoutput.SearchOptions{
			Ctx:               ctx,
			Regexp:            re,
			StartOffset:       startOff,
			MaxMatches:        limit,
			ContextLines:      ctxLines,
			SkipPartialPrefix: skipPartial,
			DeferEOFFragment:  deferEOF,
		},
	)
	if err != nil {
		return nil, artifactReadHostError(err)
	}
	if env.SkippedPartialPrefix {
		baseLine++
	}
	return formatArtifactSearchResult(env, baseLine), nil
}

func (s *Session) execArtifactReadOp(ctx context.Context, ref string, req codemode.BridgeArtifactRequest, preResolved *codemode.ResultEntry, backingRef string) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}
	deps := s.transcriptSources()
	effectiveRef := ""
	switch {
	case preResolved != nil && backingRef != "":
		effectiveRef = normalizeArtifactsRef(backingRef)
	case preResolved == nil:
		effectiveRef = normalizeArtifactsRef(ref)
	}

	switch req.Op {
	case "list":
		entries, visible := s.listOuterToolResults(req.Limit)
		out := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, outerToolResultListValue(e))
		}
		return map[string]any{"entries": out, "truncated": visible > len(out)}, nil
	case "last":
		if preResolved == nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(ref))}
		}
		out := outerToolResultLastValue(*preResolved)
		if effectiveRef != "" || req.OffsetSet || req.OffsetBytes > 0 {
			page, totalBytes, err := s.readResolvedArtifactPage(ctx, deps, preResolved, effectiveRef, req, codemode.ResultEntryInlineCap)
			if err != nil {
				return nil, err
			}
			if effectiveRef != "" {
				out["handle"] = effectiveRef
			}
			out["bytes"] = int(totalBytes)
			out["data"], out["encoding"], out["truncated"] = page.Data, page.Encoding, page.Continuation != nil
		}
		return out, nil

	case "read":
		maxBytes := req.MaxBytes
		if maxBytes <= 0 {
			maxBytes = defaultArtifactReadBytes
		}
		if maxBytes > maxArtifactReadBytes {
			maxBytes = maxArtifactReadBytes
		}
		page, _, err := s.readResolvedArtifactPage(ctx, deps, preResolved, effectiveRef, req, maxBytes)
		if err != nil {
			return nil, err
		}
		return formatArtifactReadResult(page), nil

	case "search":
		return s.searchResolvedArtifact(ctx, deps, preResolved, effectiveRef, req)
	}

	reader, total, err := s.openResolvedArtifactsSource(deps, preResolved, effectiveRef)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	switch req.Op {
	case "stat":
		linesCount, err := countReaderLines(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(ctxReaderAt{ctx: ctx, r: reader}, 0, total)})
		if err != nil {
			return nil, artifactReadHostError(err)
		}
		return map[string]any{
			"ref":   ref,
			"bytes": total,
			"lines": linesCount,
		}, nil

	case "lines":
		startLine := req.StartLine
		if startLine <= 0 {
			startLine = 1
		}
		count := req.Count
		if count <= 0 {
			count = defaultArtifactLineCount
		}
		if count > maxArtifactLineCount {
			count = maxArtifactLineCount
		}
		selected, totalLines, clippedLines, eof, err := readArtifactLineWindow(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(ctxReaderAt{ctx: ctx, r: reader}, 0, total)}, startLine, count)
		if err != nil {
			return nil, artifactReadHostError(err)
		}
		res := map[string]any{
			"lines":      selected,
			"startLine":  startLine,
			"totalLines": totalLines,
			"eof":        eof,
		}
		if len(clippedLines) > 0 {
			res["truncated"] = true
			res["clippedLines"] = clippedLines
			res["hint"] = "one or more returned lines were clipped to fit line/frame limits; use artifacts.read(ref, { offsetBytes, maxBytes }) to read their complete content"
		}
		return res, nil

	default:
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: fmt.Sprintf("invalid_request: unsupported artifact op %q", req.Op)}
	}
}

func countNewlinesBefore(ctx context.Context, r io.Reader) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(r, 32<<10)
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			count++
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

func countReaderLines(ctx context.Context, r io.Reader) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(r, 32<<10)
	lines := 0
	var lastByte byte
	sawAny := false
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			sawAny = true
			lastByte = chunk[len(chunk)-1]
			if lastByte == '\n' {
				lines++
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if sawAny && lastByte != '\n' {
				lines++
			}
			return lines, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

func readArtifactLineWindow(ctx context.Context, r io.Reader, startLine, count int) (lines []string, totalLines int, clippedLines []int, eof bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(r, 32<<10)
	lines = make([]string, 0, min(count, 64))
	endLine := startLine + count - 1
	usedBytes := len(`{"lines":[],"startLine":0,"totalLines":0,"eof":false,"truncated":true,"clippedLines":[],"hint":""}`) + 256
	budgetFull := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, false, err
		}
		// Once past the requested window or out of frame budget, count the
		// remaining lines with zero per-line string allocations.
		if totalLines >= endLine || budgetFull {
			rem, countErr := countReaderLines(ctx, br)
			if countErr != nil {
				return nil, 0, nil, false, countErr
			}
			totalLines += rem
			break
		}
		// Skip lines before startLine with ReadSlice to avoid allocating strings.
		if totalLines+1 < startLine {
			sawAny := false
			for {
				if err := ctx.Err(); err != nil {
					return nil, 0, nil, false, err
				}
				chunk, sliceErr := br.ReadSlice('\n')
				if len(chunk) > 0 {
					sawAny = true
				}
				if errors.Is(sliceErr, bufio.ErrBufferFull) {
					continue
				}
				if errors.Is(sliceErr, io.EOF) {
					if sawAny {
						totalLines++
					}
					eof = startLine+len(lines)-1 >= totalLines || totalLines == 0
					return lines, totalLines, clippedLines, eof, nil
				}
				if sliceErr != nil {
					return nil, 0, nil, false, sliceErr
				}
				if sawAny {
					totalLines++
				}
				break
			}
			continue
		}
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			totalLines++
			trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			clipped := false
			if len(trimmed) > maxArtifactLineBytes {
				trimmed = runetrim.Cut(trimmed, maxArtifactLineBytes)
				clipped = true
			}
			lineDelta := filetool.JSONEncodedBytes(trimmed) + 1
			if len(lines) == 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
				for len(trimmed) > 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
					trimmed = runetrim.Cut(trimmed, len(trimmed)/2)
					lineDelta = filetool.JSONEncodedBytes(trimmed) + 1
				}
				clipped = true
				budgetFull = true
			}
			if usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
				budgetFull = true
			} else {
				lines = append(lines, trimmed)
				usedBytes += lineDelta
				if clipped {
					clippedLines = append(clippedLines, totalLines)
					usedBytes += 12
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, 0, nil, false, readErr
		}
	}
	eof = startLine+len(lines)-1 >= totalLines || totalLines == 0
	return lines, totalLines, clippedLines, eof, nil
}

type artifactSearchMatch struct {
	Line       int      `json:"line"`
	ByteOffset int64    `json:"byteOffset"` //nolint:tagliatelle // JS artifacts.search() match contract is camelCase
	Text       string   `json:"text"`
	Before     []string `json:"before,omitempty"`
	After      []string `json:"after,omitempty"`
}

func applyArtifactHookUpdatedInput(req *codemode.BridgeArtifactRequest, backingRef *string, initialHookRef string, rawArgs json.RawMessage) error {
	var updated map[string]any
	if err := json.Unmarshal(rawArgs, &updated); err != nil {
		return fmt.Errorf("invalid_request: invalid hook updatedInput JSON: %w", err)
	}
	parseNonNegInt64 := func(key string, v any) (int64, error) {
		f, ok := v.(float64)
		if !ok || f < 0 || f != float64(int64(f)) {
			return 0, fmt.Errorf("invalid_request: %s must be a non-negative integer", key)
		}
		return int64(f), nil
	}
	for k, v := range updated {
		if v == nil {
			continue
		}
		switch k {
		case "intent":
			if _, ok := v.(string); !ok {
				return errors.New("invalid_request: intent must be a string")
			}
		case "transcript_ref":
			s, ok := v.(string)
			if !ok {
				return errors.New("invalid_request: transcript_ref must be a string")
			}
			if req.Op == "list" {
				return fmt.Errorf("invalid_request: transcript_ref rewrite cannot be honored by artifacts.%s", req.Op)
			}
			s = normalizeArtifactsRef(s)
			if backingRef != nil && *backingRef == "" && isCallResultRef(initialHookRef) && s == initialHookRef {
				continue
			}
			if !isConcreteArtifactsRef(s) {
				return errors.New("invalid_request: PreToolUse updatedInput.transcript_ref must be a concrete artifact:<id> or job:<job_id>")
			}
			if backingRef != nil {
				*backingRef = s
			} else {
				req.Ref = s
			}
		case "offset_bytes":
			off, err := parseNonNegInt64(k, v)
			if err != nil {
				return err
			}
			if req.Op != "read" && req.Op != "search" && req.Op != "last" {
				if off != 0 {
					return fmt.Errorf("invalid_request: offset_bytes rewrite cannot be honored by artifacts.%s", req.Op)
				}
				continue
			}
			req.OffsetBytes = off
			req.OffsetSet = true
		case "output_match":
			s, ok := v.(string)
			if !ok {
				return errors.New("invalid_request: output_match must be a string")
			}
			if req.Op != "search" {
				if s != "" {
					return fmt.Errorf("invalid_request: output_match rewrite cannot be honored by artifacts.%s", req.Op)
				}
				continue
			}
			req.Pattern = s
		case "context_lines":
			cl, err := parseNonNegInt64(k, v)
			if err != nil {
				return err
			}
			if req.Op != "search" {
				if cl != 0 {
					return fmt.Errorf("invalid_request: context_lines rewrite cannot be honored by artifacts.%s", req.Op)
				}
				continue
			}
			req.ContextLines = int(cl)
		default:
			return fmt.Errorf("invalid_request: hook updatedInput field %q cannot be honored by artifacts.%s", k, req.Op)
		}
	}
	return nil
}

func (h *sessionCodeBridgeHost) LLMQuery(ctx context.Context, req codemode.BridgeLLMRequest) codemode.BridgeLLMResult {
	s := h.session
	intent := req.Intent
	if intent == "" {
		intent = "llm.query"
	}
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: req.QueryID,
		CellID:      h.cellID,
		Kind:        "llm",
		Name:        "llm.query",
		Intent:      intent,
		Phase:       req.Phase,
		Status:      "started",
	})

	maxRepairs := 1
	if req.Repair != nil && !*req.Repair {
		maxRepairs = 0
	}

	res := s.completeSingleShot(ctx, singlecall.Request{
		Prompt:           req.Prompt,
		System:           req.System,
		Model:            req.Model,
		ReasoningEffort:  req.ReasoningEffort,
		DefaultLowEffort: strings.TrimSpace(req.ReasoningEffort) == "",
		Schema:           req.Schema,
		MaxTokens:        req.MaxTokens,
		MaxSchemaRepairs: maxRepairs,
		QueryID:          req.QueryID,
		CellID:           h.cellID,
		ParentCallID:     h.outerCallID,
	})
	out := codemode.BridgeLLMResult{
		Text:           res.Text,
		Data:           res.Data,
		HasSchema:      req.Schema != nil,
		RequestedRoute: res.RequestedRoute,
		ActualRoute:    res.ActualRoute,
		AttemptGroupID: res.AttemptGroupID,
		Usage:          res.Usage,
		DurationMS:     res.DurationMS,
		Err:            res.Err,
	}

	endStatus := "completed"
	endErr := ""
	if out.Err != nil {
		endStatus = "error"
		endErr = out.Err.Error()
	}
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: req.QueryID,
		CellID:      h.cellID,
		Kind:        "llm",
		Name:        out.ActualRoute,
		Intent:      intent,
		Phase:       req.Phase,
		Status:      endStatus,
		DurationMS:  out.DurationMS,
		Error:       endErr,
	})

	return out
}

func (h *sessionCodeBridgeHost) agentsHost() (codeAgentHost, error) {
	if h.session == nil || h.session.codeAgents == nil {
		return nil, codemode.ErrAgentsUnavailable
	}
	return h.session.codeAgents, nil
}

func (h *sessionCodeBridgeHost) AgentRun(ctx context.Context, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	return host.Run(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *sessionCodeBridgeHost) AgentSpawn(ctx context.Context, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return codemode.BridgeAgentSpawnResult{}, err
	}
	return host.Spawn(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *sessionCodeBridgeHost) AgentSend(ctx context.Context, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	return host.Send(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *sessionCodeBridgeHost) AgentWait(ctx context.Context, id string) (codemode.BridgeAgentResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	return host.Wait(ctx, id)
}

func (h *sessionCodeBridgeHost) AgentStop(ctx context.Context, id string) (any, error) {
	host, err := h.agentsHost()
	if err != nil {
		return nil, err
	}
	return host.Stop(ctx, id)
}

func (h *sessionCodeBridgeHost) OnPhase(phase string, _ int64) {
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "phase",
		Name:        phase,
		Intent:      phase,
		Phase:       phase,
		Status:      "started",
	})
}

func (h *sessionCodeBridgeHost) OnLog(message, phase string) {
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "log",
		Intent:      message,
		Phase:       phase,
		Status:      "completed",
	})
}

func (h *sessionCodeBridgeHost) RetainArtifact(data []byte) (string, error) {
	if h.session == nil || h.session.artifactStore == nil {
		return "", artifactstore.ErrExpired
	}
	return h.session.artifactStore.Put(data)
}

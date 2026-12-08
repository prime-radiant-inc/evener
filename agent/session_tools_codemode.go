package agent

import (
	"bufio"
	"context"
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
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/llm"
)

const (
	defaultArtifactReadBytes      = 256 << 10
	maxArtifactReadBytes          = 2 << 20
	defaultArtifactLineCount      = 500
	maxArtifactLineCount          = 5000
	defaultArtifactSearchCap      = 100
	maxArtifactSearchCap          = 1000
	maxArtifactLineBytes          = 512 << 10
	maxArtifactLinesEncodedBytes  = 2 << 20
	maxArtifactSearchEncodedBytes = 2 << 20
)

// codeAgentHost is the optional inline-delegate host seam populated by Task 12
// (delegate_inline.go). When nil, agents.* calls return codemode.ErrAgentsUnavailable.
type codeAgentHost interface {
	Run(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error)
	Spawn(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error)
	Wait(ctx context.Context, id string) (codemode.BridgeAgentResult, error)
	Stop(ctx context.Context, id string) (any, error)
	Send(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error)
	TeardownCell(ctx context.Context, outerCallID, cellID string) []string
}

// resolveCodeWorkerPool resolves the shared root-tree code worker pool for a
// session and reports whether this session owns pool-wide teardown.
//
// When cfg.CodeMode is enabled and cfg.CodeWorkerCommand is configured (and no
// pool was supplied or inherited), it wires a real SpawnFn wrapped in
// sandbox.NewCodeWorkerWrapper over execenv.PipeArgvExecutor with a scrubbed
// environment and build identity. When CodeWorkerCommand is empty in library or
// test usage without an injected pool SpawnFn, SpawnFn stays nil so run_code is
// advertised as unavailable rather than launching the host embedding binary.
func resolveCodeWorkerPool(cfg SessionConfig, env execenv.ExecutionEnvironment) (pool *codemode.WorkerPool, owns bool) {
	if cfg.codeWorkerPoolInherited {
		return cfg.codeWorkerPool, false
	}
	if cfg.codeWorkerPool != nil {
		return cfg.codeWorkerPool, true
	}
	poolCfg := codemode.PoolConfig{Clock: cfg.clock}
	if cfg.CodeMode && len(cfg.CodeWorkerCommand) > 0 {
		if pipeExec, ok := env.(execenv.PipeArgvExecutor); ok {
			exePath := strings.TrimSpace(cfg.CodeWorkerCommand[0])
			if exePath != "" {
				var facts sandbox.HostFacts
				if cfg.testOnly.sandboxProber != nil {
					facts = cfg.testOnly.sandboxProber.Probe()
				} else {
					facts = sandbox.RealProber{}.Probe()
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
	return codemode.NewWorkerPool(poolCfg), true
}

func resolveRootCodeBudget(cfg SessionConfig) *codemode.RootCodeBudget {
	if cfg.rootCodeBudgetInherited {
		return cfg.rootCodeBudget
	}
	if cfg.rootCodeBudget != nil {
		return cfg.rootCodeBudget
	}
	if cfg.CodeMode {
		return codemode.NewRootCodeBudget(codemode.BudgetConfig{Clock: cfg.clock})
	}
	return nil
}

// effectiveRootCodeBudget returns the active tree-wide RootCodeBudget from ctx
// or this session, or nil for ordinary sessions without a code budget (zero overhead).
func (s *Session) effectiveRootCodeBudget(ctx context.Context) *codemode.RootCodeBudget {
	if b := codemode.RootBudgetFromContext(ctx); b != nil {
		return b
	}
	if s != nil {
		return s.rootCodeBudget
	}
	return nil
}

// shouldGateRootCodeBudget reports whether outbound model rounds on s with ctx
// should hard-refuse when RootCodeBudget is exhausted. Descendant delegates
// (rootCodeBudgetInherited) and calls carrying an explicit cell budget on ctx
// are hard-gated; the root session's own outer turns record spend without
// aborting so the root can always synthesize completed child results.
func (s *Session) shouldGateRootCodeBudget(ctx context.Context) bool {
	if s != nil && s.cfg.rootCodeBudgetInherited {
		return true
	}
	return codemode.RootBudgetFromContext(ctx) != nil
}

// canRunCode reports whether run_code is enabled AND backed by a configured
// worker spawn capability.
func (s *Session) canRunCode() bool {
	if s == nil || !s.cfg.CodeMode || s.effectiveToolMode() == ToolModeDirect {
		return false
	}
	return s.codeWorkerPool != nil && s.codeWorkerPool.HasSpawnFn()
}

func (s *Session) isWorkerEpochTainted(epoch uint64) bool {
	if s == nil || epoch == 0 {
		return false
	}
	s.mu.Lock()
	tainted := s.taintedWorkerEpochs[epoch]
	s.mu.Unlock()
	return tainted
}

func (s *Session) markWorkerEpochTainted(epoch uint64) {
	if s == nil || epoch == 0 {
		return
	}
	s.mu.Lock()
	if s.taintedWorkerEpochs == nil {
		s.taintedWorkerEpochs = make(map[uint64]bool)
	}
	s.taintedWorkerEpochs[epoch] = true
	s.mu.Unlock()
}

func (s *Session) clearWorkerEpochTaint(epoch uint64) {
	if s == nil || epoch == 0 {
		return
	}
	s.mu.Lock()
	delete(s.taintedWorkerEpochs, epoch)
	s.mu.Unlock()
}

const (
	runCodeHybridDescription = `Run plain ES2020 async JS in a persistent QuickJS workspace (no TS/Node/fs/require/fetch/import; top-level await/return and const/let/var/function bindings survive turns and compaction; tools.*, artifacts.*, llm.query/map, agents.run/spawn, phase, store/load). All MCP server tools (tools.mcp__*) live in run_code: discover via await tools.search(q) -> {tools} or tools.list(), then invoke tools.<name>(args). Parse structured logs in JS before escalating to llm.map.`

	runCodeOnlyDescription = `Run plain ES2020 async JS in a persistent QuickJS workspace (no TS/Node/fs/require/fetch/import; top-level await/return and const/let/var/function survive turns & compaction; never bind reserved globals: tools, artifacts, llm, agents, workspace, phase, communicate, console, store, load, exit).
APIs (pass intent on nested calls; call phase(name) at stage boundaries):
- tools.shell({command,cwd?,mode?,timeout_ms?,intent}) -> {output,exit_code,truncated,artifactRef?} (buffered envs also populate stdout,stderr)
- tools.read_file({file_path,offset?,limit?,intent}) -> returns {content,raw,truncated,artifactRef?} (result.raw strips line numbers)
- tools.apply_patch({patch,intent}) | tools.edit_file({file_path,edits:[{old_string,new_string,replace_all?}],intent}) | tools.write_file({file_path,content,intent}) (new files/short scripts; use String.raw for backslashes/\x00)
- tools.web_fetch({url,question,intent}) | tools.task_list({add?,update?,intent}) | tools.grep/glob/list_dir | await tools.search(q) -> {tools}, describe(n), list(); invoke MCP/other tools as tools.<name>(args)
- artifacts.stat(ref) | artifacts.read(ref,{offsetBytes?,maxBytes?}) | artifacts.lines(ref,{startLine?,count?}) | artifacts.search(ref,pat,{limit?,contextLines?})
- llm.query(prompt,{model?,schema?,reasoning_effort?,intent?}) | llm.map(items,fn,{model?,schema?,concurrency?,on_error?}) (default low effort): parse structured logs (JSON/CSV/key=value) in JS first; escalate to llm.map in a separate cell only for unstructured text >30KB after JS filtering.
- agents.run({prompt,agent_type?,intent}) | agents.spawn({prompt,agent_type?,intent}) -> handle.wait() | agents.send(id,msg) | helpers: phase, chunks, lines, grepLines, pipeline, scheduleDAG, checkpoint, store/load.
Keep parsed datasets in named top-level [workspace] variables across turns.`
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
		Definition:    defRunCode(),
		Limit:         schema.ToolOutputLimit{MaxChars: codemode.MaxCellOutputTokens * 4, Strategy: schema.TruncHeadTail},
		ReadOnly:      false,
		CodeForbidden: true,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.execRunCode(ctx, args)
		},
	})
}

func (s *Session) execRunCode(outerTurnCtx context.Context, args map[string]any) (any, error) {
	if !s.canRunCode() {
		return nil, errors.New("run_code is unavailable in this session")
	}
	code, _ := args["code"].(string)
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("code must be a non-empty string")
	}
	timeoutMS := 0
	if v := optionalIntArg(args, "timeout_ms"); v != nil {
		timeoutMS = *v
	}
	maxOutputTokens := 0
	if v := optionalIntArg(args, "max_output_tokens"); v != nil {
		maxOutputTokens = *v
	}
	if maxOutputTokens > codemode.MaxCellOutputTokens {
		maxOutputTokens = codemode.MaxCellOutputTokens
	}
	maxOutputChars := 0
	if rt := s.reg.Get("run_code"); rt != nil && rt.Limit.MaxChars > 0 {
		maxOutputChars = rt.Limit.MaxChars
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

	epoch := lease.WorkerEpoch()
	initiallyTainted := s.isWorkerEpochTainted(epoch)
	sched := &nestedCallScheduler{}
	host := s.newCodeBridgeHost(outerTurnCtx, outerCallID, cellID, sched)

	cellRes := codemode.ExecuteCell(outerTurnCtx, codemode.CellRequest{
		CellID:           cellID,
		OuterCallID:      outerCallID,
		CellGen:          cellGen,
		Code:             code,
		TimeoutMS:        timeoutMS,
		MaxOutputTokens:  maxOutputTokens,
		MaxOutputChars:   maxOutputChars,
		InitiallyTainted: initiallyTainted,
		Lease:            lease,
		Host:             host,
		Catalog:          s.buildCodeCatalog(),
		Budget:           s.effectiveRootCodeBudget(outerTurnCtx),
		Workspace:        ws,
		Clock:            s.sclock(),
	})

	var tornDownAgents []string
	if s.codeAgents != nil {
		tornDownAgents = s.codeAgents.TeardownCell(outerTurnCtx, outerCallID, cellID)
	}
	if len(tornDownAgents) > 0 {
		notice := fmt.Sprintf("[torn_down_agents] stopped unawaited agents.spawn handle(s) on cell exit: %s (await handle.wait() inside the same cell or use agents.run(); resume settled delegates via agents.send(id, msg))", strings.Join(tornDownAgents, ", "))
		if cellRes.Output != "" && !strings.HasSuffix(cellRes.Output, "\n") {
			cellRes.Output += "\n"
		}
		cellRes.Output += notice
		if cellRes.FullOutput != "" && !strings.HasSuffix(cellRes.FullOutput, "\n") {
			cellRes.FullOutput += "\n"
		}
		cellRes.FullOutput += notice
	}

	if cellRes.PrivateTainted {
		s.markWorkerEpochTainted(epoch)
		lease.Discard()
		s.clearWorkerEpochTaint(epoch)
	} else if cellRes.DiscardWorker {
		lease.Discard()
		s.clearWorkerEpochTaint(epoch)
	} else {
		lease.Release()
	}

	ev := cellRes.Evidence.Clone()
	outerRes := tool.ExecResult{
		ToolName:         "run_code",
		CallID:           outerCallID,
		Output:           cellRes.Output,
		FullOutput:       cellRes.FullOutput,
		IsError:          !cellRes.OK,
		DurationMS:       cellRes.DurationMS,
		CodeCallEvidence: &ev,
	}

	if cellRes.ForwardedMedia != nil {
		applyForwardedMedia(&outerRes, &NestedMedia{
			Data:       cellRes.ForwardedMedia.Data,
			MediaType:  cellRes.ForwardedMedia.MediaType,
			Prompt:     cellRes.ForwardedMedia.Prompt,
			SourcePath: cellRes.ForwardedMedia.SourcePath,
		})
	}
	if len(cellRes.SettledJobs) > 0 {
		jobs := make([]NestedSettledJob, len(cellRes.SettledJobs))
		for i, j := range cellRes.SettledJobs {
			jobs[i] = NestedSettledJob{JobID: j.JobID, Status: j.Status}
		}
		attachCodeSettledJobs(&outerRes, jobs)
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
	names := s.reg.Names()
	entries := make([]codemode.CatalogEntry, 0, len(names))
	for _, canonical := range names {
		regTool := s.reg.Get(canonical)
		if regTool == nil || isCodeForbiddenTool(canonical, resultTool, regTool) {
			continue
		}
		wireName := providerToolName(canonical, nameMap)
		params := regTool.Definition.Parameters
		if canonical == "shell" && params != nil {
			params = withCodeModeShellTimeoutParam(params)
		}
		entries = append(entries, codemode.CatalogEntry{
			CanonicalName:  canonical,
			WireName:       wireName,
			NormalizedName: codemode.NormalizeToolName(wireName),
			Summary:        regTool.Definition.Description,
			ReadOnly:       regTool.ReadOnly,
			Parameters:     params,
		})
	}
	return codemode.NewCatalog(entries)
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
		"description": "Optional per-command timeout in milliseconds (extends default cell timeout up to 1800000 when outer run_code timeout_ms is omitted).",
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
	if registered == nil || isCodeForbiddenTool(canonical, h.session.resultToolName(), registered) {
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
		StructuredError: out.StructuredValue,
		ArtifactRef:     out.ArtifactRef,
		BreakerHint:     out.BreakerHint,
		PrivateEvidence: out.PrivateEvidence,
		LaunchedHandle:  out.LaunchedHandle,
		HookStopped:     out.HookStopped,
		HookStopReason:  out.HookStopReason,
		Record:          out.Record,
	}
	if out.OK {
		if out.StructuredValue != nil {
			res.Value = attachArtifactRefToStructuredValue(out.StructuredValue, out.ArtifactRef)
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
	if out.SettledJob != nil {
		res.SettledJob = &codemode.BridgeSettledJob{
			JobID:  out.SettledJob.JobID,
			Status: out.SettledJob.Status,
		}
	}
	if out.Media != nil {
		res.Media = &codemode.BridgeMedia{
			Data:       out.Media.Data,
			MediaType:  out.Media.MediaType,
			Prompt:     out.Media.Prompt,
			SourcePath: out.Media.SourcePath,
		}
	}
	return res
}

// ArtifactOp executes artifacts.stat/read/lines/search routed through shared
// read_transcript admission (registry presence, PreToolUse/PostToolUse hooks
// under canonical tool name "read_transcript", and strict artifact:<id> ref
// validation) so policies denying or rewriting read_transcript apply identically.
func (h *sessionCodeBridgeHost) ArtifactOp(ctx context.Context, req codemode.BridgeArtifactRequest) (any, error) {
	s := h.session
	if s == nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrRejected, Message: "session unavailable"}
	}
	if s.isToolHookStopped() {
		return nil, &codemode.ArtifactHostError{Code: codeErrHookStopped, Message: "artifact read fenced after post-tool hook requested stop"}
	}
	if err := s.abortIfClosing(h.outerTurnCtx); err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}
	if err := ctx.Err(); err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}
	if s.reg == nil || s.reg.Get("read_transcript") == nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrRejected, Message: "read_transcript is not authorized in this session"}
	}
	if err := s.admitToolExecution(h.outerTurnCtx); err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}

	innerCallID := "code-" + ulid.Make().String()
	hookArgs := map[string]any{
		"transcript_ref": strings.TrimSpace(req.Ref),
	}
	if req.Op == "read" && req.OffsetBytes > 0 {
		hookArgs["offset_bytes"] = req.OffsetBytes
	}
	if req.Op == "search" {
		hookArgs["output_match"] = req.Pattern
		if req.ContextLines > 0 {
			hookArgs["context_lines"] = req.ContextLines
		}
	}
	rawArgs, _ := json.Marshal(hookArgs)
	call := llm.ToolCallData{
		ID:        innerCallID,
		Name:      "read_transcript",
		Type:      "function",
		Arguments: rawArgs,
	}
	dispatchCtx := nestedDispatchContext(ctx, h.outerTurnCtx, h.outerCallID, innerCallID)

	if early, changed := s.runPreToolHooks(dispatchCtx, &call, prepareResult{Call: call}); early != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrRejected, Message: early.Output}
	} else if changed {
		var updated map[string]any
		if json.Unmarshal(call.Arguments, &updated) == nil {
			if newRef, ok := updated["transcript_ref"].(string); ok {
				req.Ref = strings.TrimSpace(newRef)
			}
			if newMatch, ok := updated["output_match"].(string); ok && req.Op == "search" {
				req.Pattern = newMatch
			}
			if newOff := optionalIntArg(updated, "offset_bytes"); newOff != nil && req.Op == "read" {
				req.OffsetBytes = int64(*newOff)
			}
			if newCtx := optionalIntArg(updated, "context_lines"); newCtx != nil && req.Op == "search" {
				req.ContextLines = *newCtx
			}
		}
	}

	ref := strings.TrimSpace(req.Ref)
	if !validArtifactTranscriptRef(ref) {
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: "invalid_request: artifact ref must be a valid artifact:<id>"}
	}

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
	val, opErr := s.execArtifactReadOp(ref, req)
	durMS := max(s.sclock().Now().Sub(startTime).Milliseconds(), 0)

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
	} else if encoded, err := json.Marshal(val); err == nil {
		execRes.Output = string(encoded)
		execRes.FullOutput = string(encoded)
	}

	_, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, execRes)
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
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

	if opErr != nil {
		return nil, opErr
	}
	return val, nil
}

func (s *Session) execArtifactReadOp(ref string, req codemode.BridgeArtifactRequest) (any, error) {
	deps := newToolDeps(s)
	reader, total, err := openArtifactTranscript(deps, ref)
	if err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	defer func() { _ = reader.Close() }()

	switch req.Op {
	case "stat":
		linesCount, err := countReaderLines(io.NewSectionReader(reader, 0, total))
		if err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
		}
		return map[string]any{
			"ref":   ref,
			"bytes": total,
			"lines": linesCount,
		}, nil

	case "read":
		offset := req.OffsetBytes
		if offset < 0 || offset > total {
			return nil, &codemode.ArtifactHostError{
				Code:    codeErrValidation,
				Message: fmt.Sprintf("invalid_request: offsetBytes %d out of range [0,%d]", offset, total),
			}
		}
		maxBytes := req.MaxBytes
		if maxBytes <= 0 {
			maxBytes = defaultArtifactReadBytes
		}
		if maxBytes > maxArtifactReadBytes {
			maxBytes = maxArtifactReadBytes
		}
		toRead := min(int64(maxBytes), total-offset)
		buf := make([]byte, int(toRead))
		n, err := io.ReadFull(io.NewSectionReader(reader, offset, toRead), buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
		}
		buf = buf[:n]
		// When not at EOF, end the page on complete UTF-8 characters so paging
		// across a multibyte rune advances offsetBytes to the rune start and
		// concatenating consecutive pages reconstructs the original text.
		if offset+int64(n) < total {
			trimmed := runetrim.TrimTrailingPartial(buf)
			if len(trimmed) > 0 {
				buf = trimmed
				n = len(buf)
			} else if n > 0 && !utf8.FullRune(buf) {
				runeCap := min(int64(utf8.UTFMax), total-offset)
				if runeCap > int64(n) {
					runeBuf := make([]byte, int(runeCap))
					rn, rErr := io.ReadFull(io.NewSectionReader(reader, offset, runeCap), runeBuf)
					if rErr == nil || errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
						if _, sz := utf8.DecodeRune(runeBuf[:rn]); sz > 0 {
							buf = runeBuf[:sz]
							n = sz
						}
					}
				}
			}
		}
		return map[string]any{
			"data":        string(buf),
			"offsetBytes": offset,
			"bytesRead":   n,
			"totalBytes":  total,
			"eof":         offset+int64(n) >= total,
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
		selected, totalLines, eof, err := readArtifactLineWindow(io.NewSectionReader(reader, 0, total), startLine, count)
		if err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
		}
		return map[string]any{
			"lines":      selected,
			"startLine":  startLine,
			"totalLines": totalLines,
			"eof":        eof,
		}, nil

	case "search":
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
			limit = defaultArtifactSearchCap
		}
		if limit > maxArtifactSearchCap {
			limit = maxArtifactSearchCap
		}
		ctxLines := min(max(req.ContextLines, 0), 10)
		matches, truncated, err := searchArtifactLines(io.NewSectionReader(reader, 0, total), re, limit, ctxLines)
		if err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
		}
		return map[string]any{
			"matches":   matches,
			"truncated": truncated,
		}, nil

	default:
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: fmt.Sprintf("invalid_request: unsupported artifact op %q", req.Op)}
	}
}

func countReaderLines(r io.Reader) (int, error) {
	br := bufio.NewReaderSize(r, 32<<10)
	lines := 0
	var lastByte byte
	sawAny := false
	for {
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

func readArtifactLineWindow(r io.Reader, startLine, count int) (lines []string, totalLines int, eof bool, err error) {
	br := bufio.NewReaderSize(r, 32<<10)
	lines = make([]string, 0, min(count, 64))
	endLine := startLine + count - 1
	usedBytes := len(`{"lines":[],"startLine":0,"totalLines":0,"eof":false}`) + 32
	budgetFull := false
	for {
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			totalLines++
			if totalLines >= startLine && totalLines <= endLine && !budgetFull {
				trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
				if len(trimmed) > maxArtifactLineBytes {
					trimmed = runetrim.Cut(trimmed, maxArtifactLineBytes)
				}
				lineDelta := jsonEncodedBytes(trimmed) + 1
				if len(lines) == 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
					for len(trimmed) > 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
						trimmed = runetrim.Cut(trimmed, len(trimmed)/2)
						lineDelta = jsonEncodedBytes(trimmed) + 1
					}
					budgetFull = true
				}
				if usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
					budgetFull = true
				} else {
					lines = append(lines, trimmed)
					usedBytes += lineDelta
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, 0, false, readErr
		}
	}
	eof = startLine+len(lines)-1 >= totalLines || totalLines == 0
	return lines, totalLines, eof, nil
}

type artifactSearchMatch struct {
	Line       int      `json:"line"`
	ByteOffset int64    `json:"byteOffset"` //nolint:tagliatelle // JS artifacts.search() match contract is camelCase
	Text       string   `json:"text"`
	Before     []string `json:"before,omitempty"`
	After      []string `json:"after,omitempty"`
}

func jsonEncodedBytes(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

func searchArtifactLines(r io.Reader, re *regexp.Regexp, limit, contextLines int) ([]artifactSearchMatch, bool, error) {
	br := bufio.NewReaderSize(r, 32<<10)
	matches := make([]artifactSearchMatch, 0)
	var beforeRing []string
	type pendingAfter struct {
		idx       int
		remaining int
	}
	var pending []pendingAfter
	var byteOffset int64
	lineNum := 0
	truncated := false
	budgetFull := false
	usedBytes := len(`{"matches":[],"truncated":false}`)

	for {
		raw, err := br.ReadString('\n')
		if len(raw) > 0 {
			lineNum++
			lineStart := byteOffset
			byteOffset += int64(len(raw))
			text := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
			if len(text) > maxArtifactLineBytes {
				text = runetrim.Cut(text, maxArtifactLineBytes)
			}

			// Feed trailing context for recent matches within the encoded frame budget.
			nextPending := pending[:0]
			if len(pending) > 0 {
				// First element adds ,"after":[...] (11 bytes) + string; subsequent add , + string.
				// +12 is strictly >= the exact JSON delta for any appended After entry.
				afterDelta := jsonEncodedBytes(text) + 12
				for _, p := range pending {
					if usedBytes+afterDelta <= maxArtifactSearchEncodedBytes {
						matches[p.idx].After = append(matches[p.idx].After, text)
						usedBytes += afterDelta
						p.remaining--
						if p.remaining > 0 {
							nextPending = append(nextPending, p)
						}
					} else {
						truncated = true
						budgetFull = true
					}
				}
			}
			pending = nextPending

			if re.MatchString(text) {
				if len(matches) >= limit || budgetFull {
					truncated = true
					if len(pending) == 0 {
						break
					}
				} else {
					m := artifactSearchMatch{
						Line:       lineNum,
						ByteOffset: lineStart,
						Text:       text,
					}
					if contextLines > 0 && len(beforeRing) > 0 {
						m.Before = append([]string(nil), beforeRing...)
					}
					mBytes := jsonEncodedBytes(m) + 1
					if len(matches) == 0 && usedBytes+mBytes > maxArtifactSearchEncodedBytes {
						// Even the first match overflows the frame budget: trim oldest Before lines,
						// then UTF-8-safely shrink Text if a single escaped line still exceeds budget.
						truncated = true
						for len(m.Before) > 0 && usedBytes+mBytes > maxArtifactSearchEncodedBytes {
							m.Before = m.Before[1:]
							mBytes = jsonEncodedBytes(m) + 1
						}
						if len(m.Before) == 0 {
							m.Before = nil
						}
						for len(m.Text) > 0 && usedBytes+mBytes > maxArtifactSearchEncodedBytes {
							m.Text = runetrim.Cut(m.Text, len(m.Text)/2)
							mBytes = jsonEncodedBytes(m) + 1
						}
					}
					if usedBytes+mBytes > maxArtifactSearchEncodedBytes {
						truncated = true
						budgetFull = true
						if len(pending) == 0 {
							break
						}
					} else {
						matches = append(matches, m)
						usedBytes += mBytes
						if contextLines > 0 && !budgetFull {
							pending = append(pending, pendingAfter{idx: len(matches) - 1, remaining: contextLines})
						}
					}
				}
			}

			if contextLines > 0 {
				if len(beforeRing) >= contextLines {
					copy(beforeRing, beforeRing[1:])
					beforeRing[len(beforeRing)-1] = text
				} else {
					beforeRing = append(beforeRing, text)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	return matches, truncated, nil
}

func (s *Session) llmPromptCache() *codemode.PromptCache {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codeLLMPromptCache == nil {
		s.codeLLMPromptCache = codemode.NewPromptCache(0)
	}
	return s.codeLLMPromptCache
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
	useCache := req.Cache == nil || *req.Cache

	runQuery := func(callCtx context.Context) codemode.BridgeLLMResult {
		res := s.completeSingleShot(callCtx, singlecall.Request{
			Prompt:                  req.Prompt,
			System:                  req.System,
			Model:                   req.Model,
			ReasoningEffort:         req.ReasoningEffort,
			DefaultLowEffort:        strings.TrimSpace(req.ReasoningEffort) == "",
			Schema:                  req.Schema,
			MaxTokens:               req.MaxTokens,
			MaxSchemaRepairs:        maxRepairs,
			AutoFastForSimpleSchema: true,
			QueryID:                 req.QueryID,
			CellID:                  h.cellID,
			ParentCallID:            h.outerCallID,
		})
		return codemode.BridgeLLMResult{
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
	}

	var out codemode.BridgeLLMResult
	if useCache {
		activeRoute := strings.TrimSpace(s.cfg.CodeLLMModel)
		if prof := s.currentProfile(); prof != nil {
			cheapProv, cheapModel := prof.CheapModelRef()
			activeRoute = prof.ID() + "/" + prof.Model() + "|" + cheapProv + "/" + cheapModel + "|" + activeRoute
		}
		out, _ = s.llmPromptCache().Do(ctx, codemode.PromptCacheKey(activeRoute, req), runQuery)
	} else {
		out = runQuery(ctx)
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

func (h *sessionCodeBridgeHost) AgentRun(ctx context.Context, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error) {
	if h.session == nil || h.session.codeAgents == nil {
		return codemode.BridgeAgentResult{}, codemode.ErrAgentsUnavailable
	}
	return h.session.codeAgents.Run(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *sessionCodeBridgeHost) AgentSpawn(ctx context.Context, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error) {
	if h.session == nil || h.session.codeAgents == nil {
		return codemode.BridgeAgentSpawnResult{}, codemode.ErrAgentsUnavailable
	}
	return h.session.codeAgents.Spawn(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *sessionCodeBridgeHost) AgentWait(ctx context.Context, id string) (codemode.BridgeAgentResult, error) {
	if h.session == nil || h.session.codeAgents == nil {
		return codemode.BridgeAgentResult{}, codemode.ErrAgentsUnavailable
	}
	return h.session.codeAgents.Wait(ctx, id)
}

func (h *sessionCodeBridgeHost) AgentStop(ctx context.Context, id string) (any, error) {
	if h.session == nil || h.session.codeAgents == nil {
		return nil, codemode.ErrAgentsUnavailable
	}
	return h.session.codeAgents.Stop(ctx, id)
}

func (h *sessionCodeBridgeHost) AgentSend(ctx context.Context, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error) {
	if h.session == nil || h.session.codeAgents == nil {
		return codemode.BridgeAgentResult{}, codemode.ErrAgentsUnavailable
	}
	return h.session.codeAgents.Send(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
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

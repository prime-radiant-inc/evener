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
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/llm"
)

const (
	defaultArtifactReadBytes      = 256 << 10
	maxArtifactReadBytes          = 2 << 20
	maxArtifactReadEncodedBytes   = 2 << 20
	defaultArtifactLineCount      = 500
	maxArtifactLineCount          = 5000
	defaultArtifactSearchCap      = 100
	maxArtifactSearchCap          = 1000
	maxArtifactLineBytes          = 512 << 10
	maxArtifactLinesEncodedBytes  = 2 << 20
	maxArtifactSearchEncodedBytes = 2 << 20
)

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

// canRunCode reports whether run_code is enabled AND backed by a configured
// worker spawn capability.
func (s *Session) canRunCode() bool {
	if s == nil || !s.cfg.CodeMode || s.effectiveToolMode() == ToolModeDirect {
		return false
	}
	return s.codeWorkerPool != nil && s.codeWorkerPool.HasSpawnFn()
}

const (
	runCodeHybridDescription = `Run plain ES2020 async JS in a persistent QuickJS workspace (no TS/Node/fs/require/fetch/import; top-level await/return and const/let/var/function bindings survive turns and compaction; tools.*, artifacts.*, phase, log, globalThis.image, globalThis.chunks, lines, grepLines, store/load). All MCP server tools (tools.<server>__<tool>) live in run_code: discover via await tools.search(q) -> [{name,summary,...}] or tools.list(), then invoke tools.<name>(args).`

	runCodeOnlyDescription = `Run plain ES2020 async JS in a persistent QuickJS workspace (no TS/Node/fs/require/fetch/import; top-level await/return and const/let/var/function survive turns & compaction; never bind reserved globals: tools, artifacts, workspace, phase, communicate, console, store, load, exit).
APIs (pass intent on nested calls; call phase(name) at stage boundaries):
- tools.shell({command,cwd?,mode?,timeout_ms?,intent}) -> {output,exit_code,truncated,job_id?,transcript_ref?,artifactRef?} (job-backed output: use tools.read_transcript({transcript_ref}); buffered envs also populate stdout,stderr)
- tools.read_file({file_path,offset?,limit?,intent}) -> returns {content,raw,truncated,artifactRef?} (result.raw strips line numbers)
- tools.apply_patch({patch,intent}) | tools.edit_file({file_path,edits:[{old_string,new_string,replace_all?}],intent}) | tools.write_file({file_path,content,intent}) (new files/short scripts; use String.raw for backslashes/\x00)
- tools.web_fetch({url,question,intent}) | tools.task_list({add?,update?,intent}) | tools.grep/glob/list_dir | await tools.search(q) -> [{name,summary,...}], describe(n), list(); invoke MCP/other tools as tools.<name>(args)
- artifacts.stat(ref) | artifacts.read(ref,{offsetBytes?,maxBytes?}) | artifacts.lines(ref,{startLine?,count?}) | artifacts.search(ref,pat,{limit?,contextLines?})
- helpers: phase, log, globalThis.image, sleep, setTimeout, globalThis.chunks, lines, grepLines, store/load.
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
		applyForwardedMedia(&outerRes, &NestedMedia{
			Data:       cellRes.ForwardedMedia.Data,
			MediaType:  cellRes.ForwardedMedia.MediaType,
			Prompt:     cellRes.ForwardedMedia.Prompt,
			SourcePath: cellRes.ForwardedMedia.SourcePath,
		})
	}
	if cellRes.OK && len(cellRes.SettledJobs) > 0 {
		var surfaced []NestedSettledJob
		for _, j := range cellRes.SettledJobs {
			if outputSurfacedSettledJob(cellRes.Output, cellRes.WorkspaceManifest, j.JobID, j.Status) {
				surfaced = append(surfaced, NestedSettledJob{JobID: j.JobID, Status: j.Status})
			}
		}
		if len(surfaced) > 0 {
			attachCodeSettledJobs(&outerRes, surfaced)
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
			Namespace:      mcpNamespaces[canonical],
			Summary:        regTool.Definition.Description,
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

	innerCallID := strings.TrimSpace(req.CallID)
	if innerCallID == "" {
		innerCallID = "code-" + ulid.Make().String()
	}
	hookArgs := map[string]any{
		"transcript_ref": strings.TrimSpace(req.Ref),
	}
	if (req.Op == "read" || req.Op == "search") && req.OffsetBytes > 0 {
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
		if err := applyArtifactHookUpdatedInput(&req, call.Arguments); err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: err.Error()}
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
	val, opErr := s.execArtifactReadOp(ctx, ref, req)
	durMS := max(s.sclock().Now().Sub(startTime).Milliseconds(), 0)

	if s.hookRunner != nil && (s.hookRunner.Has(plugin.HookPostToolUse) || s.hookRunner.Has(plugin.HookPostToolUseFailure)) {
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

func artifactReadHostError(err error) *codemode.ArtifactHostError {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}
	return &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
}

func (s *Session) execArtifactReadOp(ctx context.Context, ref string, req codemode.BridgeArtifactRequest) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
	}
	deps := newToolDeps(s)
	reader, total, err := openArtifactTranscript(deps, ref)
	if err != nil {
		return nil, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	defer func() { _ = reader.Close() }()

	switch req.Op {
	case "stat":
		linesCount, err := countReaderLines(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(reader, 0, total)})
		if err != nil {
			return nil, artifactReadHostError(err)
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
		n, err := io.ReadFull(ctxReader{ctx: ctx, r: io.NewSectionReader(reader, offset, toRead)}, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, artifactReadHostError(err)
		}
		buf = buf[:n]
		// When not at EOF, end the page on complete UTF-8 characters so paging
		// across a multibyte rune advances offsetBytes to the rune start and
		// concatenating consecutive pages reconstructs the original text.
		if offset+int64(n) < total {
			trimmed := runetrim.TrimTrailingPartial(buf)
			if len(trimmed) > 0 {
				buf = trimmed
			} else if n > 0 && !utf8.FullRune(buf) {
				runeCap := min(int64(utf8.UTFMax), total-offset)
				if runeCap > int64(n) {
					runeBuf := make([]byte, int(runeCap))
					rn, rErr := io.ReadFull(ctxReader{ctx: ctx, r: io.NewSectionReader(reader, offset, runeCap)}, runeBuf)
					if rErr == nil || errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
						if _, sz := utf8.DecodeRune(runeBuf[:rn]); sz > 0 {
							buf = runeBuf[:sz]
						}
					}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, &codemode.ArtifactHostError{Code: codeErrCanceled, Message: err.Error()}
		}
		// Ensure the JSON-encoded page stays well within the bridge's frame limit
		// even when HTML/XML angle brackets expand up to 6x or mid-rune/binary
		// pages fall back to lossless base64 via encodeRawOutputBytes.
		buf, encoding, encodedData := fitArtifactReadPageToEncodedBudget(buf, offset, total, maxArtifactReadEncodedBytes)
		n = len(buf)
		return map[string]any{
			"data":        encodedData,
			"encoding":    encoding,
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
		selected, totalLines, clippedLines, eof, err := readArtifactLineWindow(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(reader, 0, total)}, startLine, count)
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

	case "search":
		if req.Pattern == "" {
			return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: "invalid_request: pattern is required"}
		}
		if req.OffsetBytes < 0 || req.OffsetBytes > total {
			return nil, &codemode.ArtifactHostError{
				Code:    codeErrValidation,
				Message: fmt.Sprintf("invalid_request: offsetBytes %d out of range [0,%d]", req.OffsetBytes, total),
			}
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
		matches, truncated, err := searchArtifactLines(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(reader, 0, total)}, re, limit, ctxLines, req.OffsetBytes)
		if err != nil {
			return nil, artifactReadHostError(err)
		}
		return map[string]any{
			"matches":   matches,
			"truncated": truncated,
		}, nil

	default:
		return nil, &codemode.ArtifactHostError{Code: codeErrValidation, Message: fmt.Sprintf("invalid_request: unsupported artifact op %q", req.Op)}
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

func fitArtifactReadPageToEncodedBudget(buf []byte, offset, total int64, budget int) (page []byte, encoding, data string) {
	encodePage := func(cand []byte) (enc, val string, encodedLen int) {
		enc, val = encodeRawOutputBytes(cand)
		if enc == "base64" {
			// Base64 uses only ASCII [A-Za-z0-9+/=], so JSON adds just the two quotes.
			return enc, val, len(val) + 2
		}
		// Fast path: every UTF-8 byte expands at most 6x under encoding/json (\uXXXX), plus quotes.
		if len(val)*6+2 <= budget {
			return enc, val, len(val)*6 + 2
		}
		return enc, val, jsonEncodedBytes(val)
	}
	if enc, val, encodedLen := encodePage(buf); encodedLen <= budget {
		return buf, enc, val
	}
	trimForOffset := func(n int) []byte {
		cand := buf[:n]
		if offset+int64(n) < total {
			cand = runetrim.TrimTrailingPartial(cand)
		}
		return cand
	}
	lo, hi := 0, len(buf)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if _, _, encodedLen := encodePage(trimForOffset(mid)); encodedLen <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	cand := trimForOffset(lo)
	if len(cand) == 0 && len(buf) > 0 {
		_, sz := utf8.DecodeRune(buf)
		if sz <= 0 {
			sz = 1
		}
		cand = buf[:sz]
	}
	enc, val := encodeRawOutputBytes(cand)
	return cand, enc, val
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
			lineDelta := jsonEncodedBytes(trimmed) + 1
			if len(lines) == 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
				for len(trimmed) > 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
					trimmed = runetrim.Cut(trimmed, len(trimmed)/2)
					lineDelta = jsonEncodedBytes(trimmed) + 1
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

func applyArtifactHookUpdatedInput(req *codemode.BridgeArtifactRequest, rawArgs json.RawMessage) error {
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
			req.Ref = strings.TrimSpace(s)
		case "offset_bytes":
			off, err := parseNonNegInt64(k, v)
			if err != nil {
				return err
			}
			if req.Op != "read" && req.Op != "search" {
				if off != 0 {
					return fmt.Errorf("invalid_request: offset_bytes rewrite cannot be honored by artifacts.%s", req.Op)
				}
				continue
			}
			req.OffsetBytes = off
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

func searchArtifactLines(ctx context.Context, r io.Reader, re *regexp.Regexp, limit, contextLines int, startOffset int64) ([]artifactSearchMatch, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		raw, err := br.ReadString('\n')
		if len(raw) > 0 {
			lineNum++
			lineStart := byteOffset
			byteOffset += int64(len(raw))
			if startOffset > 0 {
				if byteOffset <= startOffset {
					if errors.Is(err, io.EOF) {
						break
					}
					continue
				}
				if lineStart < startOffset {
					skip := int(startOffset - lineStart)
					if skip >= len(raw) {
						if errors.Is(err, io.EOF) {
							break
						}
						continue
					}
					raw = raw[skip:]
					lineStart = startOffset
				}
			}
			fullText := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
			contextText := fullText
			if len(contextText) > maxArtifactLineBytes {
				contextText = runetrim.Cut(contextText, maxArtifactLineBytes)
			}

			// Feed trailing context for recent matches within the encoded frame budget.
			nextPending := pending[:0]
			if len(pending) > 0 {
				afterDelta := jsonEncodedBytes(contextText) + 12
				for _, p := range pending {
					if usedBytes+afterDelta <= maxArtifactSearchEncodedBytes {
						matches[p.idx].After = append(matches[p.idx].After, contextText)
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

			if truncated && len(pending) == 0 {
				break
			}
			if !truncated {
				if loc := re.FindStringIndex(fullText); loc != nil {
					if len(matches) >= limit || budgetFull {
						truncated = true
						if len(pending) == 0 {
							break
						}
					} else {
						matchText := fullText
						if len(matchText) > maxArtifactLineBytes {
							start := 0
							if loc[1] > maxArtifactLineBytes {
								start = max(loc[0]-256, 0)
							}
							win := fullText[start:]
							if start > 0 {
								win = runetrim.TrimLeadingPartialString(win)
							}
							matchText = runetrim.Cut(win, maxArtifactLineBytes)
						}
						m := artifactSearchMatch{
							Line:       lineNum,
							ByteOffset: lineStart,
							Text:       matchText,
						}
						if contextLines > 0 && len(beforeRing) > 0 {
							m.Before = append([]string(nil), beforeRing...)
						}
						mBytes := jsonEncodedBytes(m) + 1
						if len(matches) == 0 && usedBytes+mBytes > maxArtifactSearchEncodedBytes {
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
			}

			if contextLines > 0 {
				if len(beforeRing) >= contextLines {
					copy(beforeRing, beforeRing[1:])
					beforeRing[len(beforeRing)-1] = contextText
				} else {
					beforeRing = append(beforeRing, contextText)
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

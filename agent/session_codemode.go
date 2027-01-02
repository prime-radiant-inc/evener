package agent

import (
	"context"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

var probeCodeWorkerHost = func() sandbox.HostFacts {
	// The wrapper needs only the backend's facts, so the probe
	// runs without resolving the login shell's PATH.
	return sandbox.RealProber{}.Probe()
}

func resolveCodeWorkerPoolWithFacts(cfg SessionConfig, env execenv.ExecutionEnvironment, preProbed *sandbox.HostFacts) (*codemode.WorkerPool, bool, *sandbox.HostFacts) {
	return codemode.ResolveWorkerPoolWithFacts(codeWorkerPoolInputs(cfg, env, preProbed))
}

func codeWorkerPoolInputs(cfg SessionConfig, env execenv.ExecutionEnvironment, preProbed *sandbox.HostFacts) codemode.PoolInputs {
	return codemode.PoolInputs{
		CodeMode:          cfg.CodeMode,
		CodeWorkerCommand: cfg.CodeWorkerCommand,
		Pool:              cfg.codeWorkerPool,
		PoolInherited:     cfg.codeWorkerPoolInherited,
		Clock:             cfg.clock,
		Env:               env,
		PreProbedFacts:    preProbed,
		ContextFacts: func() (sandbox.HostFacts, bool) {
			return probedSandboxHostFacts(cfg.LifetimeContext)
		},
		Prober:    cfg.testOnly.sandboxProber,
		ProbeHost: func() sandbox.HostFacts { return probeCodeWorkerHost() },
	}
}

// sessionCodeModeHost adapts *Session to codemode.SessionHost.
type sessionCodeModeHost struct {
	session *Session
}

type sessionArtifactStore struct {
	session *Session
}

func (a sessionArtifactStore) Put(data []byte) (string, error) {
	if a.session == nil || a.session.artifactStore == nil {
		return "", artifactstore.ErrExpired
	}
	return a.session.artifactStore.Put(data)
}

func (a sessionArtifactStore) RetainToolArtifact(res *tool.ExecResult) string {
	return a.session.retainToolArtifact(res)
}

type sessionReadTracker struct {
	session *Session
}

func (r sessionReadTracker) WasRead(env execenv.ExecutionEnvironment, path string) bool {
	return r.session.wasFileReadIn(env, path)
}

func (r sessionReadTracker) RecordRead(path string) {
	r.session.trackReadFile(path)
}

func (r sessionReadTracker) RecordChange(path string, deleted bool) {
	r.session.trackFileChange(path, deleted)
}

func (r sessionReadTracker) ClearSubtree(env execenv.ExecutionEnvironment, path string) {
	r.session.clearSubtreeReadStateIn(env, path)
}

func newCodeModeRuntime(s *Session, pool *codemode.WorkerPool, ownsPool bool) *codemode.Runtime {
	deps := codemode.Deps{
		SessionID:                 s.id,
		CodeModeEnabled:           s.cfg.CodeMode,
		DirectMode:                s.effectiveToolMode() == ToolModeDirect,
		ResultToolName:            s.resultToolName(),
		ReadBeforeWriteWarningMsg: readBeforeWriteWarningMsg,
		Artifacts:                 sessionArtifactStore{session: s},
		Reads:                     sessionReadTracker{session: s},
		TranscriptSources:         s.transcriptSources,
		EmitActivity:              s.emitCodeCallActivity,
		NotifyToolWatch:           s.notifyNestedToolWatch,
		CompleteSingleShot:        s.completeSingleShot,
	}
	rt := codemode.NewRuntime(deps, sessionCodeModeHost{session: s}, pool, ownsPool)
	rt.SetAgentHost(newSessionCodeAgentHost(s))
	return rt
}

func (s *Session) execRunCode(ctx context.Context, args map[string]any) (any, error) {
	var outerCallID string
	if ctx != nil {
		outerCallID, _ = ctx.Value(ctxToolCallID).(string)
	}
	return s.codeMode.ExecRunCode(ctx, outerCallID, args)
}

func (s *Session) isToolHookStopped() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	stopped := s.toolHookStop
	s.mu.Unlock()
	return stopped
}

// noteOuterToolResult records one settled outer tool call in the bounded ring.
// Checking s.closing under s.mu keeps recording atomic with close teardown.
func (s *Session) noteOuterToolResult(call llm.ToolCallData, originalArgs json.RawMessage, res tool.ExecResult, artifactRef string) {
	if s == nil {
		return
	}
	entry, ok := s.codeMode.PrepareOuterToolResult(call, originalArgs, res, artifactRef)
	if !ok {
		return
	}
	s.mu.Lock()
	if !s.closing {
		s.codeMode.RecordOuterToolResult(entry)
	}
	s.mu.Unlock()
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

func (h sessionCodeModeHost) State() codemode.HostState {
	s := h.session
	if s == nil {
		return codemode.HostState{}
	}
	s.mu.Lock()
	stateDir, id := s.stateDir, s.id
	closing := s.closingOrClosedLocked()
	hookStopped := s.toolHookStop
	env := s.env
	prof := s.profile
	s.mu.Unlock()

	workDir := ""
	if strings.TrimSpace(stateDir) != "" && strings.TrimSpace(id) != "" {
		workDir = schema.SessionWorkDir(stateDir, id)
	}
	var nameMap map[string]string
	if prof != nil {
		nameMap = prof.ToolNameMap()
	}
	var runCodeLimit schema.ToolOutputLimit
	if s.reg != nil {
		if rt := s.reg.Get("run_code"); rt != nil {
			runCodeLimit = rt.Limit
		}
	}
	hasPre := s.hookRunner != nil && s.hookRunner.Has(plugin.HookPreToolUse)
	hasPost := s.hookRunner != nil && (s.hookRunner.Has(plugin.HookPostToolUse) || s.hookRunner.Has(plugin.HookPostToolUseFailure))

	return codemode.HostState{
		SessionWorkDir:   workDir,
		Clock:            s.sclock(),
		ClosingOrClosed:  closing,
		ToolHookStopped:  hookStopped,
		Env:              env,
		HasPreToolHooks:  hasPre,
		HasPostToolHooks: hasPost,
		ToolNameMap:      nameMap,
		RunCodeLimit:     runCodeLimit,
	}
}

func (h sessionCodeModeHost) LookupTool(name string) (string, codemode.ToolDescriptor, bool) {
	if h.session == nil {
		return "", codemode.ToolDescriptor{}, false
	}
	canonical := h.session.canonicalToolName(name)
	if h.session.reg == nil {
		return canonical, codemode.ToolDescriptor{}, false
	}
	rt := h.session.reg.Get(canonical)
	if rt == nil {
		return canonical, codemode.ToolDescriptor{}, false
	}
	return canonical, codemode.ToolDescriptor{
		CanonicalName: canonical,
		ReadOnly:      rt.ReadOnly,
		Definition:    rt.Definition,
	}, true
}

func (h sessionCodeModeHost) Catalog() codemode.CatalogSnapshot {
	s := h.session
	if s == nil || s.reg == nil {
		return codemode.CatalogSnapshot{}
	}
	names := s.reg.Names()
	tools := make([]codemode.ToolDescriptor, 0, len(names))
	for _, canonical := range names {
		if rt := s.reg.Get(canonical); rt != nil {
			tools = append(tools, codemode.ToolDescriptor{
				CanonicalName: canonical,
				ReadOnly:      rt.ReadOnly,
				Definition:    rt.Definition,
			})
		}
	}
	return codemode.CatalogSnapshot{
		Tools:                  tools,
		NameMap:                s.currentToolNameMap(),
		MCPNamespaces:          s.mcpToolNamespaces(),
		ShellNestedDescription: tool.DefShellNestedReader(detachSupportedBy(s.currentEnv()), s.canInstructTool("read_transcript")).Description,
	}
}

func (h sessionCodeModeHost) AdmitExecution(outerTurnCtx context.Context, checkLease bool) error {
	if checkLease {
		return h.session.admitToolExecution(outerTurnCtx)
	}
	return h.session.abortIfClosing(outerTurnCtx)
}

func nestedDispatchContext(cellCtx, outerTurnCtx context.Context, outerCallID, innerCallID string) context.Context {
	ctx := context.WithValue(cellCtx, ctxToolCallID, innerCallID)
	if outerCallID != "" {
		ctx = context.WithValue(ctx, ctxOuterToolCallID, outerCallID)
	}
	if outerTurnCtx != nil && ctx.Value(delegateRunLeaseContextKey{}) == nil {
		if lease, ok := outerTurnCtx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok {
			ctx = context.WithValue(ctx, delegateRunLeaseContextKey{}, lease)
		}
	}
	return ctx
}

func (h sessionCodeModeHost) RunPreToolHooks(ctx context.Context, meta codemode.NestedCallContext, call *llm.ToolCallData, prep toolexec.PrepareResult) (*tool.ExecResult, map[string]any) {
	dispatchCtx := nestedDispatchContext(ctx, meta.OuterTurnCtx, meta.OuterCallID, meta.InnerCallID)
	return h.session.runPreToolHooksWithUpdated(dispatchCtx, call, prep)
}

func (h sessionCodeModeHost) RunPostToolHooks(ctx context.Context, meta codemode.NestedCallContext, call llm.ToolCallData, res tool.ExecResult) (*tool.ExecResult, bool, string) {
	dispatchCtx := nestedDispatchContext(ctx, meta.OuterTurnCtx, meta.OuterCallID, meta.InnerCallID)
	return h.session.runPostToolHooksWithStatus(dispatchCtx, call, res)
}

func (h sessionCodeModeHost) DispatchNestedTool(cellCtx context.Context, req codemode.NestedToolDispatch) tool.ExecResult {
	dispatchCtx := nestedDispatchContext(cellCtx, req.Meta.OuterTurnCtx, req.Meta.OuterCallID, req.Meta.InnerCallID)
	res := h.session.dispatchToolCall(dispatchCtx, req.Call, false)
	escCall := req.EscalationCall
	if escCall.Name == "" {
		escCall = req.Call
	}
	if denied, ok := sandbox.AsDenied(res.Err); ok && h.session.escalationAllowed(escCall.Name, denied) {
		if req.BeforeEscalate != nil {
			proceed, release := req.BeforeEscalate()
			if !proceed {
				return res
			}
			defer release()
		}
		res = h.session.escalateOnSandboxDenialWithIDs(dispatchCtx, escCall.Name, req.Meta.OuterCallID, escCall.ID, res, toolCallRerunner{session: h.session, call: escCall}.run)
	}
	return res
}

func (s *Session) emitCodeCallActivity(ev events.CodeCallActivityData) {
	if s == nil {
		return
	}
	s.emit(ev)
	if ev.Status == "started" && ev.Intent != "" {
		if intentLine := appwire.Excerpt(ev.Intent, appwire.MaxIntentRunes); intentLine != "" {
			s.noteParentJobIntent(intentLine)
		}
	}
}

func (s *Session) notifyNestedToolWatch(toolName, callID string, args json.RawMessage, output, errText string, toolState json.RawMessage) {
	if s == nil || s.jobManager == nil || toolName == "" {
		return
	}
	data := events.ToolCallEndData{
		ToolName:      toolName,
		CallID:        callID,
		ArgumentsJSON: strings.TrimSpace(string(args)),
		ToolState:     toolState,
	}
	if errText != "" {
		data.Error, data.ErrorBytes = events.BoundToolField(errText)
	} else {
		data.Output, data.OutputBytes = events.BoundToolField(output)
	}
	ev := events.SessionEvent{
		Kind:       events.EventToolCallEnd,
		Timestamp:  s.sclock().Now(),
		SessionID:  s.id,
		Data:       data,
		Provenance: provenance.Clone(s.activeCausalProvenance()),
	}
	s.jobManager.onSessionEvent(ev)
}

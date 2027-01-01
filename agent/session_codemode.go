package agent

import (
	"context"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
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

func newCodeModeRuntime(s *Session, pool *codemode.WorkerPool, ownsPool bool) *codemode.Runtime {
	rt := codemode.NewRuntime(sessionCodeModeHost{session: s}, pool, ownsPool)
	rt.SetAgentHost(newSessionCodeAgentHost(s))
	return rt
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

func (h sessionCodeModeHost) SessionID() string { return h.session.id }

func (h sessionCodeModeHost) SessionWorkDir() string {
	s := h.session
	if s == nil {
		return ""
	}
	s.mu.Lock()
	stateDir, id := s.stateDir, s.id
	s.mu.Unlock()
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(id) == "" {
		return ""
	}
	return schema.SessionWorkDir(stateDir, id)
}

func (h sessionCodeModeHost) Clock() clock.Clock { return h.session.sclock() }

func (h sessionCodeModeHost) CodeModeEnabled() bool {
	return h.session != nil && h.session.cfg.CodeMode
}

func (h sessionCodeModeHost) IsDirectMode() bool {
	return h.session != nil && h.session.effectiveToolMode() == ToolModeDirect
}

func (h sessionCodeModeHost) IsClosingOrClosed() bool {
	return h.session.isClosingOrClosed()
}

func (h sessionCodeModeHost) IsToolHookStopped() bool {
	return h.session.isToolHookStopped()
}

func (h sessionCodeModeHost) AbortIfClosing(outerTurnCtx context.Context) error {
	return h.session.abortIfClosing(outerTurnCtx)
}

func (h sessionCodeModeHost) AdmitToolExecution(outerTurnCtx context.Context) error {
	return h.session.admitToolExecution(outerTurnCtx)
}

func (h sessionCodeModeHost) CanonicalToolName(name string) string {
	return h.session.canonicalToolName(name)
}

func (h sessionCodeModeHost) ResultToolName() string {
	return h.session.resultToolName()
}

func (h sessionCodeModeHost) ToolNameMap() map[string]string {
	return h.session.currentToolNameMap()
}

func (h sessionCodeModeHost) LookupTool(canonical string) (codemode.ToolDescriptor, bool) {
	if h.session == nil || h.session.reg == nil {
		return codemode.ToolDescriptor{}, false
	}
	rt := h.session.reg.Get(canonical)
	if rt == nil {
		return codemode.ToolDescriptor{}, false
	}
	return codemode.ToolDescriptor{
		CanonicalName: canonical,
		ReadOnly:      rt.ReadOnly,
		Definition:    rt.Definition,
	}, true
}

func (h sessionCodeModeHost) ListTools() []codemode.ToolDescriptor {
	if h.session == nil || h.session.reg == nil {
		return nil
	}
	names := h.session.reg.Names()
	out := make([]codemode.ToolDescriptor, 0, len(names))
	for _, canonical := range names {
		if rt := h.session.reg.Get(canonical); rt != nil {
			out = append(out, codemode.ToolDescriptor{
				CanonicalName: canonical,
				ReadOnly:      rt.ReadOnly,
				Definition:    rt.Definition,
			})
		}
	}
	return out
}

func (h sessionCodeModeHost) MCPToolNamespaces() map[string]string {
	return h.session.mcpToolNamespaces()
}

func (h sessionCodeModeHost) ShellNestedDescription() string {
	return tool.DefShellNestedReader(detachSupportedBy(h.session.env), h.session.canInstructTool("read_transcript")).Description
}

func (h sessionCodeModeHost) RunCodeLimit() schema.ToolOutputLimit {
	if h.session == nil || h.session.reg == nil {
		return schema.ToolOutputLimit{}
	}
	if rt := h.session.reg.Get("run_code"); rt != nil {
		return rt.Limit
	}
	return schema.ToolOutputLimit{}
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

func (h sessionCodeModeHost) NestedDispatchContext(cellCtx context.Context, meta codemode.NestedCallContext) context.Context {
	return nestedDispatchContext(cellCtx, meta.OuterTurnCtx, meta.OuterCallID, meta.InnerCallID)
}

func (h sessionCodeModeHost) OuterCallIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(ctxToolCallID).(string)
	return id
}

func (h sessionCodeModeHost) DispatchToolCall(ctx context.Context, call llm.ToolCallData, emitStream bool) tool.ExecResult {
	return h.session.dispatchToolCall(ctx, call, emitStream)
}

func (h sessionCodeModeHost) EscalationAllowed(toolName string, denied *sandbox.DeniedError) bool {
	return h.session.escalationAllowed(toolName, denied)
}

func (h sessionCodeModeHost) EscalateSandboxDenial(dispatchCtx context.Context, outerCallID string, call llm.ToolCallData, res tool.ExecResult) tool.ExecResult {
	return h.session.escalateOnSandboxDenialWithIDs(dispatchCtx, call.Name, outerCallID, call.ID, res, toolCallRerunner{session: h.session, call: call}.run)
}

func (h sessionCodeModeHost) HasPreToolHooks() bool {
	return h.session != nil && h.session.hookRunner != nil && h.session.hookRunner.Has(plugin.HookPreToolUse)
}

func (h sessionCodeModeHost) HasPostToolHooks() bool {
	return h.session != nil && h.session.hookRunner != nil && (h.session.hookRunner.Has(plugin.HookPostToolUse) || h.session.hookRunner.Has(plugin.HookPostToolUseFailure))
}

func (h sessionCodeModeHost) RunPreToolHooks(ctx context.Context, call *llm.ToolCallData, prep toolexec.PrepareResult) (*tool.ExecResult, bool) {
	return h.session.runPreToolHooks(ctx, call, prep)
}

func (h sessionCodeModeHost) RunPreToolHooksWithUpdated(ctx context.Context, call *llm.ToolCallData, prep toolexec.PrepareResult) (*tool.ExecResult, map[string]any) {
	return h.session.runPreToolHooksWithUpdated(ctx, call, prep)
}

func (h sessionCodeModeHost) RunPostToolHooksWithStatus(ctx context.Context, call llm.ToolCallData, res tool.ExecResult) (*tool.ExecResult, bool, string) {
	return h.session.runPostToolHooksWithStatus(ctx, call, res)
}

func (h sessionCodeModeHost) EmitCodeCallActivity(ev events.CodeCallActivityData) {
	s := h.session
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

func (h sessionCodeModeHost) NotifyNestedToolWatch(toolName, callID string, args json.RawMessage, output, errText string, toolState json.RawMessage) {
	s := h.session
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

func (h sessionCodeModeHost) PutArtifact(data string) (string, error) {
	return h.session.putArtifact(data)
}

func (h sessionCodeModeHost) PutArtifactBytes(data []byte) (string, error) {
	if h.session == nil || h.session.artifactStore == nil {
		return "", artifactstore.ErrExpired
	}
	return h.session.artifactStore.Put(data)
}

func (h sessionCodeModeHost) RetainToolArtifact(res *tool.ExecResult) string {
	return h.session.retainToolArtifact(res)
}

func (h sessionCodeModeHost) TranscriptSources() *transcripttool.Sources {
	return h.session.transcriptSources()
}

func (h sessionCodeModeHost) CompleteSingleShot(ctx context.Context, req singlecall.Request) singlecall.Result {
	return h.session.completeSingleShot(ctx, req)
}

func (h sessionCodeModeHost) CurrentEnv() execenv.ExecutionEnvironment {
	return h.session.currentEnv()
}

func (h sessionCodeModeHost) ReadBeforeWriteWarning(env execenv.ExecutionEnvironment, path string) string {
	return h.session.readBeforeWriteWarningIn(env, path)
}

func (h sessionCodeModeHost) ReadBeforeWriteWarningMsg() string {
	return readBeforeWriteWarningMsg
}

func (h sessionCodeModeHost) WasFileRead(env execenv.ExecutionEnvironment, path string) bool {
	return h.session.wasFileReadIn(env, path)
}

func (h sessionCodeModeHost) TrackReadFile(path string) {
	h.session.trackReadFile(path)
}

func (h sessionCodeModeHost) TrackFileChange(path string, deleted bool) {
	h.session.trackFileChange(path, deleted)
}

func (h sessionCodeModeHost) ClearSubtreeReadState(env execenv.ExecutionEnvironment, path string) {
	h.session.clearSubtreeReadStateIn(env, path)
}

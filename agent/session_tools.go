package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/readhistory"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// ctxKey is a private type for context keys in this package.
type ctxKey string

// ctxToolCallID carries the tool call ID into tool execution closures via context.
const ctxToolCallID ctxKey = "toolCallID"

// ctxOuterToolCallID carries the enclosing provider tool call ID (such as
// run_code's call.ID) into nested tool executions so round-level commit queues
// bind to the outer tool-result turn while ctxToolCallID retains the inner
// call ID for hooks and audit records.
const ctxOuterToolCallID ctxKey = "outerToolCallID"

// ctxToolItemID carries the provider/tool item ID into tool execution closures via context.
const ctxToolItemID ctxKey = "toolItemID"

// ctxCommunicateOutputSchema carries a delegate result schema into spawnAgent
// without changing the subagent tool signature.
const ctxCommunicateOutputSchema ctxKey = "communicateOutputSchema"

// ctxDelegationAllowance carries the granted delegation_allowance into child
// session spawn plumbing. createDelegate validates the grant (strictly less than
// the parent's own allowance) and sets this; prepareSubagentRun copies it onto
// the child's spawnConfig.
const ctxDelegationAllowance ctxKey = "delegationAllowance"

// ctxWatchParent carries the non-transitive parent observation grant into child
// session spawn plumbing. createDelegate sets it from delegate(watch_parent=true);
// prepareSubagentRun copies it onto the child's spawnConfig.
const ctxWatchParent ctxKey = "watchParent"

// ctxParentDelegateID carries the delegate handle that owns a child session
// into spawn plumbing so parent-source watches can route back to that child.
const ctxParentDelegateID ctxKey = "parentDelegateID"

// ctxIsolation carries delegate(isolation:"worktree") into child session spawn
// plumbing without changing prepareSubagentRun's signature (native worktree
// tools spec §9). createDelegate sets it after successfully creating the
// delegate's isolation lane; prepareSubagentRun copies it onto the child's
// spawnConfig, which session_init.go reads to unconditionally deny
// manage_worktree regardless of the agent type's base tool policy.
const ctxIsolation ctxKey = "isolation"

// ctxDelegateSandboxPolicy carries an explicit per-delegate sandbox request (a
// *sandbox.SandboxPolicy already validated against the parent's box by
// createDelegate's no-escalation floor) into child session spawn plumbing.
// prepareSubagentRun re-resolves it against the child's lane + memoized host facts
// and EnableSandbox's the child env with it, overriding whatever policy the
// working-dir re-root inherited from the parent. Absent = inherit the parent's box
// (today's behavior).
const ctxDelegateSandboxPolicy ctxKey = "delegateSandboxPolicy"

const (
	defaultAgentName = "default"

	// The execution guard catches eligibility changes after registration.
	askUserUnavailableErr = admission.AskUserUnavailableErr

	// askUserAckText confirms posting. The answer arrives as separate input.
	askUserAckText = admission.AskUserAckText

	// askUserToolName is the question tool's name. Ask behavior is keyed on this
	// name string rather than on the registration — tool.Registry.executeCall
	// normalizes arguments by the call's name, and restore derives pending
	// questions from "ask_user" results — so the result tool must not take it
	// even where no question tool is registered (registerCommunicateTool).
	askUserToolName = "ask_user"
)

var delegationPromptToolNames = []string{
	"delegate",
	"delegate_send",
	"job_status",
	"job_list",
	"job_stop",
	"job_watch",
	"read_transcript",
	"shell",
}

// delegateReportWholeMaxChars is the delivery budget for a delegate_send reply.
// It applies to the complete formatted reply; a larger reply keeps the
// registry's TruncTail cut and, when retention succeeds, its retained-artifact
// reference. See
// docs/superpowers/specs/2026-10-24-issue-4088-delegate-report-truncation.md
// for the measurement and the per-reply and earlier-results scope.
const delegateReportWholeMaxChars = 50_000

// resultToolName returns the effective name for the communicate tool.
// ToolsOnly sessions omit communicate so external ACP harnesses own replies.
func (s *Session) resultToolName() string {
	if s.cfg.ToolsOnly {
		return ""
	}
	if s.cfg.ResultToolName != "" {
		return s.cfg.ResultToolName
	}
	return tool.DefaultResultToolName
}

func (s *Session) resultToolNameOverride() string {
	if s.cfg.ToolsOnly {
		return ""
	}
	if s.cfg.ResultToolName == tool.DefaultResultToolName {
		return ""
	}
	return s.cfg.ResultToolName
}

// hasQuietCommunicateCall reports whether calls holds a communicate call that
// asked to log quietly and end the turn.
func (s *Session) hasQuietCommunicateCall(calls []llm.ToolCallData) bool {
	name := s.resultToolName()
	for _, call := range calls {
		if s.canonicalToolName(call.Name) != name {
			continue
		}
		if _, quiet, ok := schema.CommunicateArgsOutcome(json.RawMessage(call.SentArguments())); ok && quiet {
			return true
		}
	}
	return false
}

func (s *Session) newToolResultsTurn(m llm.Message) schema.Turn {
	t := schema.NewTurn(schema.TurnToolResults, m)
	t.ResultToolName = s.resultToolNameOverride()
	return t
}

// registerTool registers a custom tool at runtime.
func (s *Session) registerTool(name, description string, params map[string]any, fn func(ctx context.Context, args any) (any, error)) {
	// s.reg self-synchronizes (see the Session.mu lock discipline comment), so
	// Register itself can happen outside s.mu. But the cache rebuild below
	// writes s.toolAdvert/s.cachedSystemPrompt and reads s.env/s.envInfo,
	// all of which mu guards — those must happen under lock, mirroring
	// SetModel's pattern, so they can't race a concurrent env swap or model
	// switch.
	_ = s.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        name,
			Description: description,
			Parameters:  params,
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return fn(ctx, args)
		},
	})
	// Rebuild caches so the new tool appears in tool defs and system prompt.
	s.mu.Lock()
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(s.env) // already holding s.mu; currentEnv() would deadlock
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
}

func (s *Session) canonicalToolName(name string) string {
	return toolcatalog.CanonicalName(name, s.currentProfile().ToolNameMap())
}

func (s *Session) canonicalizeToolNames(names []string) []string {
	return toolcatalog.CanonicalizeNames(names, s.currentProfile().ToolNameMap())
}

// providerVisibleToolNames reads s.profile directly: its prompt-composition
// caller chain (buildPromptData -> availableAgentEntries ->
// delegateCapabilityRoster) already runs under a held s.mu, and s.mu is not
// reentrant, so taking the lock here would deadlock prompt rendering.
func (s *Session) providerVisibleToolNames(names []string) []string {
	if s == nil || s.profile == nil {
		return append([]string(nil), names...)
	}
	return toolcatalog.ProviderVisibleNames(names, s.toolNameMap())
}

// currentToolNameMap reads s.currentProfile().ToolNameMap() under s.mu.
// Tool handlers running outside prompt rendering use this to safely access the active profile.
func (s *Session) currentToolNameMap() map[string]string {
	if s == nil {
		return nil
	}
	prof := s.currentProfile()
	if prof == nil {
		return nil
	}
	return prof.ToolNameMap()
}

func (s *Session) toolNameMap() map[string]string {
	if s == nil || s.profile == nil {
		return nil
	}
	return s.profile.ToolNameMap()
}

// providerVisibleToolName is providerVisibleToolNames for a single name, for
// prose that must address one tool by the name this model actually has. An
// unknown name passes through, so the caller never renders an empty tool name.
//
// It takes s.mu for the profile read (via currentProfile) rather than going
// through the method above, because its callers are OFF the turn goroutine —
// the job-tree drain — where a model switch could otherwise race the read.
func (s *Session) providerVisibleToolName(name string) string {
	visible := toolcatalog.ProviderVisibleNames([]string{name}, s.currentProfile().ToolNameMap())
	if len(visible) == 0 {
		return name
	}
	return visible[0]
}

// admitToolExecution enforces session-closing and delegate-lease tool admission
// shared by direct execTool and nested execNestedTool calls.
func (s *Session) admitToolExecution(ctx context.Context) error {
	if err := s.abortIfClosing(ctx); err != nil {
		return err
	}
	if lease, ok := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok && s.delegateController != nil {
		if err := s.delegateController.BeginTool(lease); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) currentAdmittedDirectTools() *toolcatalog.Admitted {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defs := s.toolAdvert.Definitions()
	var nameMap map[string]string
	if s.profile != nil {
		nameMap = s.profile.ToolNameMap()
	}
	s.mu.Unlock()
	return toolcatalog.SnapshotAdmitted(defs, nameMap)
}

func (s *Session) execTool(ctx context.Context, call llm.ToolCallData, finishReason string) tool.ExecResult {
	return s.execToolWithAdmitted(ctx, call, finishReason, nil)
}

func (s *Session) execToolWithAdmitted(ctx context.Context, call llm.ToolCallData, finishReason string, admitted *toolcatalog.Admitted) tool.ExecResult {
	if err := s.admitToolExecution(ctx); err != nil {
		return skippedToolResult(call, err)
	}
	// There is deliberately no separate unleased-tool refusal here. Tool
	// admission cannot read the queue: a watch notice that arrives
	// while the provider is answering an ADMITTED ordinary turn is news for a
	// later request, and the calls in hand belong to the request the provider
	// already answered. Refusing them would return errors for valid calls and
	// drop work the turn owns.
	//
	// The rule is enforced one level up instead: a tool call exists only as the
	// answer to a model request, and every model request passes admission in
	// prepareModelRequestWithError. There, dropUnleasedWatchAttentionTurns
	// omits a stable child's watch rows that the attention fold identifies as
	// pending from an unleased turn's presented history. Tools of a leased
	// request keep their BeginTool accounting above.

	// Self-heal off-distribution tool calls before hooks/dispatch. Snapshot the
	// provider name-map here (execTool runs outside s.mu) — never lock inside
	// providerToolName, which has under-lock callers (SetModel).
	nameMap := s.currentProfile().ToolNameMap()
	effectiveAdmitted := admitted
	if effectiveAdmitted == nil && (s.isCodeModeOnlySurface() || (s.cfg.CodeMode && s.effectiveToolMode() == ToolModeDirect)) {
		effectiveAdmitted = s.currentAdmittedDirectTools()
	}
	var visibleNames []string
	regTool := s.reg.Get(call.Name)
	if effectiveAdmitted != nil {
		visibleNames = effectiveAdmitted.VisibleRegisteredNames(s.reg)
		if !effectiveAdmitted.AllowsCanonical(toolcatalog.CanonicalName(call.Name, nameMap)) {
			regTool = nil
		}
	} else {
		visibleNames = toolcatalog.ProviderVisibleNames(s.reg.Names(), nameMap)
	}
	requestedVisible := toolcatalog.ProviderName(call.Name, nameMap)
	// Snapshot the model's original argument bytes before toolexec.PrepareToolCall may
	// replace them with the repaired form. The live tool-call events carry
	// these bytes so they agree with the reload path, which uses
	// SentArguments() (RawArguments when the original was invalid JSON, else
	// the recorded Arguments). For VALID JSON the reload path's recorded
	// Arguments are the transcript-persisted canonical form (compacted and
	// HTML-escaped by encoding/json), so canonicalize valid bytes the same
	// way here; preserve the exact original bytes only for INVALID JSON (the
	// malformed cases where reload surfaces RawArguments verbatim).
	originalArgs := call.Arguments
	argsJSON := string(originalArgs)
	if json.Valid(originalArgs) {
		if canonical, err := json.Marshal(originalArgs); err == nil {
			argsJSON = string(canonical)
		}
	}
	prep := toolexec.PrepareToolCall(call, shelltool.NarrowToolForDiagnostics(regTool, s.currentEnv()), visibleNames, requestedVisible, s.resultToolName(), finishReason)
	call = prep.Call
	prevalidated := true
	if len(prep.Changes) > 0 {
		repaired := events.ToolCallRepairedData{
			ToolName: call.Name,
			CallID:   call.ID,
			Changes:  toolexec.ChangeStrings(prep.Changes),
		}
		s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeToolRepair, ToolRepair: &schema.ToolRepairNotice{ToolName: repaired.ToolName, CallID: repaired.CallID, Changes: repaired.Changes}})
		s.emit(repaired)
	}

	if early, changed := s.runPreToolHooks(ctx, &call, prep); early != nil {
		return *early
	} else if changed {
		// Preparation validated the original arguments. A hook may replace
		// any semantic task field, so dispatch this changed call through the
		// normal PreValidate path while unchanged prepared calls still avoid
		// running that hook twice.
		prevalidated = false
	}
	s.execToolCheckpoint("after_pre_hook")
	if err := s.abortIfClosing(ctx); err != nil {
		return skippedToolResult(call, err)
	}
	// PostToolBatch renders this round's calls after dispatch, and the
	// arguments that actually ran are the ones a hook should see: a repair or
	// a PreToolUse updatedInput rewrote them after the model's bytes were read.
	s.recordDispatchedToolArguments(call)

	isResultTool := call.Name == s.resultToolName()
	startData := events.ToolCallStartData{
		ToolName:      call.Name,
		CallID:        call.ID,
		ArgumentsJSON: argsJSON,
		IsResultTool:  isResultTool,
	}
	// Promote intent to the top-level event field for observability.
	var args map[string]any
	if !prep.RawArgumentsRejected && len(originalArgs) > 0 && json.Valid(originalArgs) {
		_ = json.Unmarshal(originalArgs, &args)
	}
	// The parent-report line for this call, excerpted once below.
	intentLine := ""
	if d := toolStartDescription(args); d != "" {
		startData.Description = d
		// The excerpt decides what the row may state: a whitespace-only
		// intent excerpts to the empty line, and an empty report is the
		// execution-start clear's word, so a call stating nothing real
		// reports nothing and the previous line stands.
		intentLine = appwire.Excerpt(d, appwire.MaxIntentRunes)
	}
	s.execToolCheckpoint("before_side_effects")
	toolEventOpen := false
	closeToolEvent := func() {
		if toolEventOpen {
			s.toolEventsWG.Done()
			toolEventOpen = false
		}
	}
	if err := s.withResponseSideEffects(ctx, func() {
		s.toolEventsWG.Add(1)
		toolEventOpen = true
		s.emit(startData)
		// The report rides the start's own serialized, cancellation-checked
		// block: parallel read-only calls admit starts in lock order, so the
		// newest admitted start's line is the one that stands, and a call
		// cancelled before admission reports nothing at all.
		if intentLine != "" {
			s.noteParentJobIntent(intentLine)
		}
	}); err != nil {
		return skippedToolResult(call, err)
	}
	s.execToolCheckpoint("after_start")
	defer closeToolEvent()
	emitCanceledEnd := func(err error) {
		res := skippedToolResult(call, err)
		s.responseSideEffectsMu.Lock()
		s.emit(events.ToolCallEndData{
			ToolName:      res.ToolName,
			CallID:        res.CallID,
			ArgumentsJSON: argsJSON,
			IsResultTool:  isResultTool,
			Error:         res.FullOutput,
		})
		s.responseSideEffectsMu.Unlock()
		closeToolEvent()
	}

	// Session-level tools (subagents) are registered in the registry with closures.
	ctx = context.WithValue(ctx, ctxToolCallID, call.ID)
	if call.ItemID != "" {
		ctx = context.WithValue(ctx, ctxToolItemID, call.ItemID)
	}
	if err := s.abortIfClosing(ctx); err != nil {
		emitCanceledEnd(err)
		return skippedToolResult(call, err)
	}
	var res tool.ExecResult
	if prep.PrevalErr != "" {
		res = tool.ExecResult{
			ToolName:   call.Name,
			CallID:     call.ID,
			Output:     prep.PrevalErr,
			FullOutput: prep.PrevalErr,
			IsError:    true,
			PrevalOnly: true,
			Err:        prep.Err,
		}
	} else {
		res = s.dispatchToolCall(ctx, call, prevalidated)
	}
	// M7: on a sandbox denial in an interactive root session, raise a human approval
	// card and block HERE — between dispatch and the TOOL_CALL_END emit, so the tool
	// item stays "in progress" while the human decides. On approve, re-dispatch this
	// one call through a grant-scoped env clone (the granted leaf threaded on ctx);
	// on deny/interrupt/close, the typed denial flows on to the model unchanged. A
	// non-sandbox error, a non-interactive/subagent session, or an ineligible denial
	// all pass through untouched (escalateOnSandboxDenial is a no-op for them).
	res = s.escalateOnSandboxDenial(ctx, call.Name, res, toolCallRerunner{session: s, call: call}.run)
	droppedUnknown := slices.ContainsFunc(prep.Changes, func(c repair.Change) bool { return c.Kind == repair.ChangeDropUnknown })
	if (prep.PrevalErr != "" || res.Rejected || droppedUnknown) && s.isDeferredTool(call.Name) {
		res.DeferredSchemaRecovery = true
		res.DeferredSchemaRecoverySteer = prep.PrevalErr == "" && !res.Rejected && !res.IsError
	}
	s.execToolCheckpoint("after_execute")
	if err := s.errIfClosing(); err != nil {
		emitCanceledEnd(err)
		return skippedToolResult(call, err)
	}

	s.responseSideEffectsMu.Lock()
	s.execToolCheckpoint("after_side_effect_lock")
	if err := s.errIfClosing(); err != nil {
		s.emit(events.ToolCallEndData{
			ToolName:      call.Name,
			CallID:        call.ID,
			ArgumentsJSON: argsJSON,
			IsResultTool:  isResultTool,
			Error:         skippedToolResult(call, err).FullOutput,
		})
		s.responseSideEffectsMu.Unlock()
		closeToolEvent()
		return skippedToolResult(call, err)
	}
	outputRef := s.retainToolArtifact(&res)
	outputRef = toolexec.StageToolOutputFold(call, &res, outputRef, s.cfg.ToolOutputLimits, contextmgr.OneTurnGrepFoldMinBytes, s.putArtifact)
	// Emit output deltas (best-effort). Even for non-streaming tools, this gives consumers a uniform
	// incremental event pattern that mirrors provider LLM streaming.
	full := res.FullOutput
	const chunk = 4000
	// Each delta ends on a rune boundary. A consumer that reassembles the
	// deltas of an output the end event only excerpts cannot recover a rune
	// split across two events, because JSON encoding of a partial rune yields
	// replacement characters.
	for i := 0; i < len(full); {
		delta := runetrim.Cut(full[i:], chunk)
		if delta == "" {
			// No rune start in the window: output that is not UTF-8 at all.
			// Emit the raw bytes rather than dropping them; nothing intact is
			// being split here.
			delta = full[i:min(i+chunk, len(full))]
		}
		s.emit(events.ToolCallOutputDeltaData{
			ToolName: res.ToolName,
			CallID:   res.CallID,
			Delta:    delta,
		})
		i += len(delta)
	}

	endData := events.ToolCallEndData{
		ToolName:      res.ToolName,
		CallID:        res.CallID,
		ArgumentsJSON: argsJSON,
		IsResultTool:  isResultTool,
		ToolState:     res.ToolState,
		OutputRef:     outputRef,
	}
	// A tool that returned image bytes says so here, by sha. The bytes
	// themselves ride to the transcript with the tool-result turn and are never
	// on this event -- a dashboard fetches them from whichever server publishes
	// the thread, which is why the descriptor carries no URL. Without this the
	// image is invisible to anyone watching live: it only reappears when the
	// session is read back off disk.
	if img, ok := events.ToolResultOutputImage(res.ToolName, res.ImageData, res.ImageMediaType); ok {
		endData.OutputImages = []events.OutputImage{img}
	}
	if res.IsError {
		endData.Error, endData.ErrorBytes = events.BoundToolField(res.FullOutput)
		endData.PrevalOnly = res.PrevalOnly
	} else {
		endData.Output, endData.OutputBytes = events.BoundToolField(res.FullOutput)
	}
	s.emit(endData)
	s.responseSideEffectsMu.Unlock()
	closeToolEvent()

	if early := s.runPostToolHooks(ctx, call, res); early != nil {
		return *early
	}

	s.noteOuterToolResult(call, originalArgs, res, outputRef)
	return res
}

// dispatchToolCall executes one registered tool call through the registry and
// applies the session-level dispatch invariants shared by execTool and
// execNestedTool: stop_hook_active clearing, duration measurement, and repeat
// read_file tracking.
func (s *Session) dispatchToolCall(ctx context.Context, call llm.ToolCallData, prevalidated bool) tool.ExecResult {
	toolStart := s.sclock().Now()
	var readPath string
	var readBefore readhistory.Stamp
	trackRepeat := false
	if call.Name == "read_file" {
		if path, ok := s.readFilePath(call.Arguments); ok {
			readBefore, trackRepeat = statReadStamp(path)
			readPath = path
		}
	}
	var res tool.ExecResult
	if prevalidated {
		res = s.reg.ExecutePreparedCall(ctx, s.currentEnv(), call)
	} else {
		res = s.reg.ExecuteCall(ctx, s.currentEnv(), call)
	}
	if call.Name != s.resultToolName() && !res.Rejected {
		s.stopHookActive.Store(false)
	}
	res.DurationMS = s.sclock().Now().Sub(toolStart).Milliseconds()
	if trackRepeat && !res.IsError {
		s.noteReadFileRepeat(readPath, readBefore, &res)
	}
	return res
}

// errorResult is a tool result that reports msg as the call's failed output.
func errorResult(call llm.ToolCallData, msg string) tool.ExecResult {
	return tool.ExecResult{
		ToolName:   call.Name,
		CallID:     call.ID,
		Output:     msg,
		FullOutput: msg,
		IsError:    true,
	}
}

// runPreToolHooks runs the PreToolUse hooks for call. A non-nil early result
// ends the call without dispatch (a hook denial, a failed context delivery or
// an unusable updatedInput). changed reports that a hook replaced call's
// arguments, so the prepared call's validation no longer applies.
func (s *Session) runPreToolHooks(ctx context.Context, call *llm.ToolCallData, prep toolexec.PrepareResult) (early *tool.ExecResult, changed bool) {
	early, updated := s.runPreToolHooksWithUpdated(ctx, call, prep)
	return early, len(updated) > 0
}

func (s *Session) runPreToolHooksWithUpdated(ctx context.Context, call *llm.ToolCallData, prep toolexec.PrepareResult) (early *tool.ExecResult, updated map[string]any) {
	// A runner with none registered skips building the input and dispatching a
	// hook that cannot run; the zero result is what an unmatched dispatch
	// returns anyway.
	if s.hookRunner == nil || !s.hookRunner.Has(plugin.HookPreToolUse) {
		return nil, nil
	}
	hi := s.toolHookInput(plugin.HookPreToolUse, *call, prep.RawArgumentsRejected)
	registered := s.reg.Get(call.Name)
	if registered == nil {
		registered = &tool.RegisteredTool{}
	}
	if !prep.RawArgumentsRejected && registered.UnmarshalArgs != nil {
		hi.UnmarshalToolArguments = registered.UnmarshalArguments
	}

	preResult := s.hookRunner.RunPreToolUse(s.apiLogContext(ctx), hi)
	for _, m := range preResult.ModelContext {
		if err := s.deliverHookContext(m); err != nil {
			res := errorResult(*call, err.Error())
			return &res, nil
		}
	}
	for _, m := range preResult.UserMessages {
		s.deliverHookUserMessage(m)
	}
	// continue:false stops the tool call, like a deny: the tool never runs and
	// the model gets the hook's stopReason as the call's error result. A
	// stop outranks any allow the same dispatch returned, so it is checked
	// before updatedInput is applied. Like a deny, it returns before the
	// stop_hook_active reset below: the work a Stop hook's block asked for is
	// still undone.
	if !prep.RawArgumentsRejected && preResult.Stopped {
		stopMsg := s.hookStopText(preResult.StopReason, "Tool call stopped by hook")
		res := errorResult(*call, stopMsg)
		return &res, nil
	}
	if !prep.RawArgumentsRejected && preResult.Denied {
		denyMsg := "Tool call denied by hook"
		if preResult.DenyMessage != "" {
			denyMsg = preResult.DenyMessage
		}
		res := errorResult(*call, denyMsg)
		return &res, nil
	}
	if !prep.RawArgumentsRejected && len(preResult.UpdatedInput) > 0 {
		if err := applyUpdatedToolInput(call, *registered, preResult.UpdatedInput); err != nil {
			res := errorResult(*call, "invalid hook updatedInput: "+err.Error())
			return &res, nil
		}
		return nil, preResult.UpdatedInput
	}
	return nil, nil
}

// runPostToolHooks runs the post-tool hooks for a dispatched call: PostToolUse
// when the call succeeded, PostToolUseFailure when it failed after dispatch. A
// non-nil early result replaces res because a hook's context could not be
// delivered.
func (s *Session) runPostToolHooks(ctx context.Context, call llm.ToolCallData, res tool.ExecResult) *tool.ExecResult {
	early, _, _ := s.runPostToolHooksWithStatus(ctx, call, res)
	return early
}

// runPostToolHooksWithStatus runs PostToolUse or PostToolUseFailure and also
// reports whether a hook requested continue:false (which latches
// s.toolHookStop) along with its trimmed stop reason.
func (s *Session) runPostToolHooksWithStatus(ctx context.Context, call llm.ToolCallData, res tool.ExecResult) (*tool.ExecResult, bool, string) {
	// A runner with neither post-tool event registered skips building an input
	// for a dispatch that cannot match; every result it would carry is zero.
	if s.hookRunner == nil || (!s.hookRunner.Has(plugin.HookPostToolUse) && !s.hookRunner.Has(plugin.HookPostToolUseFailure)) {
		return nil, false, ""
	}
	// PostToolUse is Claude's success event: a call that errored after
	// dispatch reports PostToolUseFailure instead, and a pre-execution refusal
	// (Rejected) or a call that never left the session (PrevalOnly) fires
	// neither. res.Output rather than FullOutput is the error text because it
	// is the model-facing text Claude means by the failed tool's result.
	// Deliberate divergence: Claude fires PostToolUseFailure for a Bash command
	// that exits nonzero, while evener fires PostToolUse, because a nonzero
	// shell exit is a SUCCESS here (agent/transcript/failures.go, Jesse's
	// 2026-10-16 ruling — that rule also drives transcript glyphs, failure
	// counts, and loop detection).
	var hookResult hooks.RunResult
	switch {
	case !res.IsError:
		hi := s.toolHookInput(plugin.HookPostToolUse, call, false)
		hi.ToolResult = res.FullOutput   // legacy alias
		hi.ToolResponse = res.FullOutput // official field
		hookResult = s.hookRunner.RunPostToolUse(s.apiLogContext(ctx), hi)
	case !res.PrevalOnly && !res.Rejected:
		hi := s.toolHookInput(plugin.HookPostToolUseFailure, call, false)
		hi.Error = res.Output
		hi.DurationMS = &res.DurationMS
		// A real cancel returns through skippedToolResult/emitCanceledEnd
		// before this point, so the flag is always false here rather than
		// inferred.
		notInterrupt := false
		hi.IsInterrupt = &notInterrupt
		hookResult = s.hookRunner.RunPostToolUseFailure(s.apiLogContext(ctx), hi)
	}
	for _, m := range hookResult.ModelContext {
		if err := s.deliverHookContext(m); err != nil {
			// Preserve execution state when a hook fails after the tool ran.
			failed := errorResult(call, err.Error())
			failed.ToolState = res.ToolState
			return &failed, false, ""
		}
	}
	for _, m := range hookResult.UserMessages {
		s.deliverHookUserMessage(m)
	}
	// continue:false on either tool post-hook ends the TURN, not the call:
	// the tool already ran, so the stop is recorded for the round loop, which
	// persists these results first and then ends the turn through
	// finishProcessingAtFailureBoundary (the same tail PostToolBatch's block
	// uses). The reason becomes a user warning and a steering turn there.
	if hookResult.Stopped {
		stopReason := strings.TrimSpace(hookResult.StopReason)
		s.mu.Lock()
		if !s.toolHookStop {
			s.toolHookStop = true
			s.toolHookStopReason = stopReason
		}
		s.mu.Unlock()
		return nil, true, stopReason
	}
	return nil, false, ""
}

func (s *Session) execToolCheckpoint(name string) {
	if checkpoint := s.cfg.testOnly.execToolCheckpoint; checkpoint != nil {
		checkpoint(name)
	}
}

func (s *Session) rerunToolWithGrant(ctx context.Context, call llm.ToolCallData) tool.ExecResult {
	env := s.currentEnv()
	if grant, ok := invocationGrant(ctx); ok {
		if g, gok := env.(sandboxGranter); gok {
			env = g.WithSandboxInvocationGrant(grant.path, grant.target)
		}
	}
	rerunStart := s.sclock().Now()
	// A human just approved this exact call, so the repeated-call breaker must
	// not refuse it — its whole job is to stop the model repeating itself.
	result := s.reg.ExecuteCall(tool.WithBreakerBypass(ctx), env, call)
	result.DurationMS = s.sclock().Now().Sub(rerunStart).Milliseconds()
	return result
}

type toolCallRerunner struct {
	session *Session
	call    llm.ToolCallData
}

func (r toolCallRerunner) run(ctx context.Context) tool.ExecResult {
	return r.session.rerunToolWithGrant(ctx, r.call)
}

// toolStartDescription resolves the tool-call-start Description from a tool call's
// decoded arguments: the "intent" field, else empty. Pure over the args map,
// so the promotion order is fuzzable in isolation.
func toolStartDescription(args map[string]any) string {
	if v, ok := args["intent"].(string); ok && v != "" {
		return v
	}
	return ""
}

func applyUpdatedToolInput(call *llm.ToolCallData, registered tool.RegisteredTool, updated map[string]any) error {
	if call == nil || len(updated) == 0 {
		return nil
	}
	args := map[string]any{}
	if len(call.Arguments) > 0 {
		if err := registered.UnmarshalArguments(call.Arguments, &args); err != nil {
			return err
		}
	}
	maps.Copy(args, updated)
	b, err := json.Marshal(args)
	if err != nil {
		return err
	}
	call.Arguments = json.RawMessage(b)
	return nil
}

func skippedToolResult(call llm.ToolCallData, err error) tool.ExecResult {
	msg := "tool skipped: session is closing"
	if err != nil && !errors.Is(err, context.Canceled) {
		msg = "tool skipped: " + err.Error()
	}
	return tool.ExecResult{
		ToolName:   call.Name,
		CallID:     call.ID,
		Output:     msg,
		FullOutput: msg,
		IsError:    true,
	}
}

func codeCallsAndUsageFromResults(results []tool.ExecResult) ([]schema.CodeCallEvidence, llm.Usage, string) {
	var codeCalls []schema.CodeCallEvidence
	var usage llm.Usage
	var cacheRead int
	var cacheWrite int
	var reasoning int
	var lastGenID string

	for i, res := range results {
		if res.CodeCallEvidence == nil {
			continue
		}
		ev := res.CodeCallEvidence.Clone()
		if ev.OuterCallID == "" {
			ev.OuterCallID = res.CallID
		}
		if ev.ResultOrdinal == 0 {
			ev.ResultOrdinal = i
		}
		codeCalls = append(codeCalls, ev)
		if ev.WorkspaceGenID != "" {
			lastGenID = ev.WorkspaceGenID
		}
		for _, llmCall := range ev.LLMCalls {
			if llmCall.InputTokens > 0 || llmCall.OutputTokens > 0 || llmCall.CacheReadTokens > 0 ||
				llmCall.CacheWriteTokens > 0 || llmCall.ReasoningTokens > 0 || llmCall.TotalTokens > 0 {
				usage.InputTokens += llmCall.InputTokens
				usage.OutputTokens += llmCall.OutputTokens
				if llmCall.TotalTokens > 0 {
					usage.TotalTokens += llmCall.TotalTokens
				} else {
					usage.TotalTokens += llmCall.InputTokens + llmCall.OutputTokens
				}
				if llmCall.CacheReadTokens > 0 {
					cacheRead += llmCall.CacheReadTokens
				}
				if llmCall.CacheWriteTokens > 0 {
					cacheWrite += llmCall.CacheWriteTokens
				}
				if llmCall.ReasoningTokens > 0 {
					reasoning += llmCall.ReasoningTokens
				}
			}
		}
	}
	if cacheRead > 0 {
		usage.CacheReadTokens = &cacheRead
	}
	if cacheWrite > 0 {
		usage.CacheWriteTokens = &cacheWrite
	}
	if reasoning > 0 {
		usage.ReasoningTokens = &reasoning
	}
	return schema.BoundCodeCallsEvidence(codeCalls), usage, lastGenID
}

func (s *Session) appendCanceledToolResults(calls []llm.ToolCallData, results []tool.ExecResult, err error) {
	if len(calls) == 0 {
		return
	}
	if err == nil {
		err = context.Canceled
	}
	s.resolveToolRoundSchemas(calls, results)
	parts := make([]llm.ContentPart, 0, len(calls))
	for i, call := range calls {
		res := tool.ExecResult{}
		if i < len(results) {
			res = results[i]
		}
		if res.CallID == "" {
			msg := "tool canceled: " + err.Error()
			res = tool.ExecResult{
				ToolName:   call.Name,
				CallID:     call.ID,
				Output:     msg,
				FullOutput: msg,
				IsError:    true,
			}
		}
		parts = append(parts, llm.ContentPart{
			Kind:                 llm.ContentToolResult,
			SchemaDisclosureKeys: schemaKeysForPart(res.SchemaDisclosureKeys),
			ToolResult: &llm.ToolResultData{
				ToolCallID:     res.CallID,
				Name:           res.ToolName,
				Content:        res.Output,
				IsError:        res.IsError,
				PrevalOnly:     res.PrevalOnly,
				DurationMS:     res.DurationMS,
				ToolState:      res.ToolState,
				ImageData:      res.ImageData,
				ImageMediaType: res.ImageMediaType,
			},
		})
	}
	persistedParts := conversation.ProjectToolResultsForTranscript(calls, results, parts)
	liveParts := stageLiveToolResultParts(s, results, parts)
	liveTurn := s.newToolResultsTurn(llm.Message{Role: llm.RoleTool, Content: liveParts})
	persistedTurn := liveTurn
	persistedTurn.Message = llm.Message{Role: llm.RoleTool, Content: persistedParts}
	codeCalls, codeUsage, lastGenID := codeCallsAndUsageFromResults(results)
	if len(codeCalls) > 0 {
		liveTurn.CodeCalls = schema.NewCodeCalls(codeCalls)
		persistedTurn.CodeCalls = liveTurn.CodeCalls.Clone()
		if hasSingleCallUsage(codeUsage) {
			liveTurn.Usage = codeUsage
			persistedTurn.Usage = codeUsage
		}
	}
	if lastGenID != "" {
		_ = s.commitToolResultsSynced(liveTurn, persistedTurn, nil, false, lastGenID)
		return
	}
	if slices.ContainsFunc(results, func(r tool.ExecResult) bool { return r.ToolName == askUserToolName && !r.IsError }) {
		// The question of a canceled round is over. Recorded late, behind
		// whatever ended it, its acknowledgement would ask it again after a
		// restart.
		s.recordTurn(liveTurn, persistedTurn)
		return
	}
	_ = s.recordToolResults(transcript.DoorBuffered, liveTurn, persistedTurn)
}

func (s *Session) appendToolResults(ctx context.Context, calls []llm.ToolCallData, results []tool.ExecResult, parts []llm.ContentPart) error {
	var persistErr error
	// Computed before the durable append: the round's use_skill executions carry
	// their pending identity in the tool-state side channel (or a typed error),
	// and it attaches to the recorded turn's SkillTurnState first.
	skillState := s.skillTurnStateForToolRound(calls, results)
	codeCalls, codeUsage, lastGenID := codeCallsAndUsageFromResults(results)
	workspaceCommit := lastGenID != ""
	if abortErr := s.withResponseSideEffects(ctx, func() {
		commits := s.takeDelegateDeliveryCommits(calls)
		if len(commits) != 0 {
			if observe := s.cfg.testOnly.delegateDeliveryCommitsTaken; observe != nil {
				observe()
			}
			// This is the last cancellation observation before transcript persistence.
			// Once it passes, the durable append below owns the commit point and must
			// finish rather than roll back a write that may already have started.
			if persistErr = ctx.Err(); persistErr != nil {
				abortDelegateToolCallDeliveryCommits(commits)
				if workspaceCommit {
					s.rollbackCodeWorkspace()
				}
				return
			}
		}
		// Obligations must be durable BEFORE the carrier turn that announces them
		// is recorded — the same order admitSkillActivationBatch holds for the
		// selection route. A crash or failed save in between must never leave a
		// durable carrier whose obligation the snapshot lost, because a later fold
		// would then drop the body with nothing left to reload it. The reverse
		// window is the safe one: an obligation whose carrier never landed
		// re-delivers from its recorded source at the next dispatch seam.
		if persistErr = s.persistSkillToolObligations(skillState); persistErr != nil {
			// The round will not persist, so release the inline delivery receipts
			// it acquired before the failure and leave their durable heads
			// replayable.
			abortDelegateToolCallDeliveryCommits(commits)
			if workspaceCommit {
				s.rollbackCodeWorkspace()
			}
			return
		}
		persistedParts := conversation.ProjectToolResultsForTranscript(calls, results, parts)
		liveParts := stageLiveToolResultParts(s, results, parts)
		live := llm.Message{Role: llm.RoleTool, Content: liveParts}
		persisted := llm.Message{Role: llm.RoleTool, Content: persistedParts}
		liveTurn := s.newToolResultsTurn(live)
		liveTurn.SkillState = skillState.Clone()
		persistedTurn := liveTurn
		persistedTurn.Message = persisted
		persistedTurn.SkillState = skillState.Clone()
		if len(codeCalls) > 0 {
			liveTurn.CodeCalls = schema.NewCodeCalls(codeCalls)
			persistedTurn.CodeCalls = liveTurn.CodeCalls.Clone()
			if hasSingleCallUsage(codeUsage) {
				liveTurn.Usage = codeUsage
				persistedTurn.Usage = codeUsage
			}
		}
		if len(commits) != 0 || skillState != nil || workspaceCommit {
			persistErr = s.commitToolResultsSynced(liveTurn, persistedTurn, commits, skillState != nil, lastGenID)
		} else if hasTerminalJobResult(calls, results) || slices.ContainsFunc(results, func(r tool.ExecResult) bool {
			return r.ToolName == "display_html" && !r.IsError && len(r.ToolState) != 0
		}) {
			// These results settle state elsewhere once they are durable, so
			// a refused write ends the turn although the results are kept.
			persistErr = s.recordToolResults(transcript.DoorDurable, liveTurn, persistedTurn)
		} else {
			_ = s.recordToolResults(transcript.DoorBuffered, liveTurn, persistedTurn)
		}
		if persistErr != nil {
			return
		}
		persistErr = s.flushPendingDelegateDeliveries()
		if persistErr != nil {
			return
		}
		// Persist the completed tool round so resumed sessions always include
		// tool_result turns for any prior assistant tool calls.
		s.maybeAutoSave()
		s.announceReadableToolResultImages(results)
	}); abortErr != nil {
		// The tool round will not persist, so release any inline delivery receipts
		// it acquired before cancellation and leave their durable heads replayable.
		abortDelegateToolCallDeliveryCommits(s.takeDelegateDeliveryCommits(calls))
		if ctx.Err() != nil && !s.isClosingOrClosed() {
			s.appendCanceledToolResults(calls, results, abortErr)
		} else if workspaceCommit {
			s.rollbackCodeWorkspace()
		}
		return abortErr
	}
	return persistErr
}

func (s *Session) queueDelegateDeliveryCommit(callID string, commit *delegateToolResultCommit) {
	if s == nil || callID == "" || commit == nil {
		return
	}
	s.delegateDeliveryMu.Lock()
	s.mu.Lock()
	closing := s.closingOrClosedLocked()
	s.mu.Unlock()
	if closing {
		s.delegateDeliveryMu.Unlock()
		_, _ = commit.Complete(false)
		return
	}
	if s.delegateDeliveryCommits == nil {
		s.delegateDeliveryCommits = make(map[string][]*delegateToolResultCommit)
	}
	s.delegateDeliveryCommits[callID] = append(s.delegateDeliveryCommits[callID], commit)
	s.delegateDeliveryMu.Unlock()
	commit.controller.noteDelegateDeliveryCommitQueued(commit.token)
}

func (s *Session) abortDelegateDeliveryCommits() {
	if s == nil {
		return
	}
	s.delegateDeliveryMu.Lock()
	commits := s.delegateDeliveryCommits
	s.delegateDeliveryCommits = nil
	s.delegateDeliveryMu.Unlock()
	for _, pending := range commits {
		for _, commit := range pending {
			if commit != nil {
				_, _ = commit.Complete(false)
			}
		}
	}
}

func (s *Session) drainQueuedDelegateDeliveryCommits(callID string, match func(*delegateToolResultCommit) bool) []*delegateToolResultCommit {
	s.delegateDeliveryMu.Lock()
	defer s.delegateDeliveryMu.Unlock()
	pending := s.delegateDeliveryCommits[callID]
	if len(pending) == 0 {
		return nil
	}
	var drained []*delegateToolResultCommit
	kept := pending[:0]
	for _, commit := range pending {
		if match(commit) {
			drained = append(drained, commit)
		} else {
			kept = append(kept, commit)
		}
	}
	if len(kept) == 0 {
		delete(s.delegateDeliveryCommits, callID)
	} else {
		s.delegateDeliveryCommits[callID] = kept
	}
	return drained
}

// abortQueuedDelegateDeliveryCommitsFor removes and aborts only the queued
// delivery commits matching targets under callID, leaving commits belonging to
// other (settled) inline children intact for appendToolResults.
func (s *Session) abortQueuedDelegateDeliveryCommitsFor(callID string, targets map[*delegateToolResultCommit]bool) {
	if s == nil || callID == "" || len(targets) == 0 {
		return
	}
	toAbort := s.drainQueuedDelegateDeliveryCommits(callID, func(commit *delegateToolResultCommit) bool {
		return targets[commit]
	})
	for _, commit := range toAbort {
		if commit != nil {
			_, _ = commit.Complete(false)
		}
	}
}

type delegateToolCallDeliveryCommit struct {
	toolCallID string
	commit     *delegateToolResultCommit
}

func abortDelegateToolCallDeliveryCommits(commits []delegateToolCallDeliveryCommit) {
	for _, binding := range commits {
		if binding.commit != nil {
			_, _ = binding.commit.Complete(false)
		}
	}
}

// flushQueuedDelegateDeliveryCommitsFor acknowledges already-received inline
// delivery commits belonging to delegateID under callID so a follow-up
// agents.send to that same child within the same run_code cell is not blocked
// behind its own prior generation's uncommitted head delivery.
func (s *Session) flushQueuedDelegateDeliveryCommitsFor(callID, delegateID string) error {
	if s == nil || callID == "" || delegateID == "" {
		return nil
	}
	toCommit := s.drainQueuedDelegateDeliveryCommits(callID, func(commit *delegateToolResultCommit) bool {
		return commit != nil && commit.delegateID == delegateID
	})
	if len(toCommit) == 0 {
		return nil
	}
	for _, commit := range toCommit {
		if commit != nil && commit.controller != nil {
			commit.controller.noteDelegateDeliveryCommitTaken(commit.token)
		}
	}
	completed, err := completeDelegateDeliveryCommits(toCommit)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, plans := range completed {
		if pErr := s.executeDelegateMutationPlans(plans); pErr != nil {
			errs = append(errs, pErr)
		}
	}
	if err != nil {
		s.requeueReplayableDelegateDeliveries(nil)
	}
	return errors.Join(errs...)
}

func (s *Session) takeDelegateDeliveryCommits(calls []llm.ToolCallData) []delegateToolCallDeliveryCommit {
	s.delegateDeliveryMu.Lock()
	var commits []delegateToolCallDeliveryCommit
	for _, call := range calls {
		for _, commit := range s.delegateDeliveryCommits[call.ID] {
			commits = append(commits, delegateToolCallDeliveryCommit{toolCallID: call.ID, commit: commit})
		}
		delete(s.delegateDeliveryCommits, call.ID)
	}
	s.delegateDeliveryMu.Unlock()
	for _, binding := range commits {
		if binding.commit != nil {
			binding.commit.controller.noteDelegateDeliveryCommitTaken(binding.commit.token)
		}
	}
	return commits
}

// commitToolResultsSynced persists a durability-owning TurnToolResults via
// DoorSynced (delegate deliveries, use_skill carriers, and/or code_workspace
// generation commits). It separates the transcript commit point from
// post-commit reconciliation:
//   - synced (writeErr == nil): promotes code_workspace/head.json immediately
//     after the transcript commit and before post-commit delivery plans run.
//   - retained-unsynced (errors.Is(writeErr, transcript.ErrRetainedUnsynced)):
//     adopts the turn into history without duplicating it, and defers head.json
//     promotion until sync is confirmed.
//   - absent (err != nil): aborts delivery commits, clears the round-local
//     staged head so subsequent cells restore from durable head.json, and
//     surfaces the error. The results are not kept for a later write: what they
//     report is undone with them.
func (s *Session) commitToolResultsSynced(liveTurn, persistedTurn schema.Turn, commits []delegateToolCallDeliveryCommit, hasSkillState bool, lastGenID string) error {
	if len(commits) != 0 {
		var deliveries []schema.DelegateDeliveryCommit
		for _, binding := range commits {
			if binding.commit != nil {
				deliveries = append(deliveries, schema.DelegateDeliveryCommit{
					ToolCallID: binding.toolCallID,
					DeliveryID: binding.commit.deliveryID,
				})
			}
		}
		// The live history turn carries the commits too: inline cause adoption reads
		// them off the history a later request presents (stagePresentedAttentionCoverage),
		// and the live turn is what joins history. Only the provider projection is
		// built from Message alone, so the private delivery IDs never reach the wire.
		liveTurn.DelegateDeliveryCommits = deliveries
		persistedTurn.DelegateDeliveryCommits = append([]schema.DelegateDeliveryCommit(nil), deliveries...)
	}
	var writeErr error
	if err := s.appendTurnAfterTranscriptWrite(
		persistedTurn,
		func() error {
			writeErr = s.writeTranscriptSyncedLocked(persistedTurn)
			return writeErr
		},
		func() {
			s.history = append(s.history, liveTurn)
			s.recordCommittedCodeWorkspaceLocked(liveTurn.CodeCalls.Slice())
		},
	); err != nil {
		abortDelegateToolCallDeliveryCommits(commits)
		if lastGenID != "" {
			s.rollbackCodeWorkspace()
		}
		if hasSkillState {
			s.emit(delivery.WarningDataFromError("recording a skill carrier turn failed", err))
		} else if len(commits) == 0 {
			s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
		}
		return err
	}
	var promoteErr error
	if lastGenID != "" && writeErr == nil {
		if err := s.codeMode.WorkspaceStore().PromoteHead(lastGenID); err != nil {
			promoteErr = err
			s.emit(events.WarningData{Message: fmt.Sprintf("code workspace head promotion failed: %v", err)})
		}
	}
	var completionErrs []error
	if promoteErr != nil {
		completionErrs = append(completionErrs, promoteErr)
	}
	requeue := false
	// commits come grouped by tool call; each call's run completes in order.
	var run []*delegateToolResultCommit
	for i, binding := range commits {
		if binding.commit != nil {
			run = append(run, binding.commit)
		}
		if i+1 < len(commits) && commits[i+1].toolCallID == binding.toolCallID {
			continue
		}
		completed, err := completeDelegateDeliveryCommits(run)
		run = nil
		if err != nil {
			completionErrs = append(completionErrs, err)
			requeue = true
		}
		for _, plans := range completed {
			if err := s.executeDelegateMutationPlans(plans); err != nil {
				completionErrs = append(completionErrs, err)
			}
		}
	}
	if requeue {
		s.requeueReplayableDelegateDeliveries(nil)
	}
	return errors.Join(completionErrs...)
}

func (s *Session) rollbackCodeWorkspace() {
	s.codeMode.RollbackWorkspace()
}

func (s *Session) recordCommittedCodeWorkspaceLocked(codeCalls []schema.CodeCallEvidence) {
	s.codeMode.RecordCommittedWorkspace(codeCalls)
}

// announceReadableToolResultImages names the round's tool calls whose result
// image bytes just became fetchable, and is called from inside the same
// side-effect bundle as the write that made them so.
//
// A tool result's bytes reach a reader only through the round's tool-result
// turn, and rounds persist whole: between the TOOL_CALL_END that announces an
// image by sha and the write above, the bytes exist nowhere a reader can look.
// That gap is as long as the round's remaining calls take — microseconds for a
// single-call round, the length of a build for an image read batched with one
// (kata v3dv). The descriptor on TOOL_CALL_END is true when it is emitted; this
// is the separate fact that it can now be acted on.
//
// Two things it deliberately does not announce. A round whose results carry no
// image bytes says nothing at all — this sits on the busiest path in the
// system and must stay silent on it. And a session with no transcript writer
// says nothing either: there is no file for a reader to fetch from, so an
// announcement would be the same unfulfillable promise this exists to remove.
func (s *Session) announceReadableToolResultImages(results []tool.ExecResult) {
	if !s.hasTranscriptWriter() {
		return
	}
	var callIDs []string
	for _, r := range results {
		if _, ok := events.ToolResultOutputImage(r.ToolName, r.ImageData, r.ImageMediaType); ok {
			callIDs = append(callIDs, r.CallID)
		}
	}
	if len(callIDs) == 0 {
		return
	}
	s.emit(events.ToolResultImagesPersistedData{CallIDs: callIDs})
}

// hasTranscriptWriter reports whether this session has somewhere durable to put
// a turn. Nil is the ordinary answer for a session with no state directory, and
// also for one whose writer could not be opened — transcript.Writer.Append is
// nil-safe, so both report a write as successful and drop it.
func (s *Session) hasTranscriptWriter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transcript != nil
}

// Resolve and stat before taking readFilesMu: resolveFilePath takes s.mu,
// and clearPriorReads takes readFilesMu under s.mu.
func (s *Session) trackReadFile(path string) {
	abs := s.resolveFilePath(path)
	stamp, ok := statReadStamp(abs)
	s.readFilesMu.Lock()
	s.readHistory.RecordRead(abs, stamp, ok)
	s.readFilesMu.Unlock()
}

func (s *Session) wasFileReadIn(env execenv.ExecutionEnvironment, path string) bool {
	abs := resolvePathIn(env, path)
	s.readFilesMu.RLock()
	seen := s.readHistory.WasRead(abs)
	s.readFilesMu.RUnlock()
	return seen
}

const readBeforeWriteWarningMsg = "[WARNING: Writing to file that has not been read in this session. Consider reading first.]\n"

// clearSubtreeReadStateIn removes tracked read-before-write rail entries
// for path itself and any descendant under path + Separator (e.g. after rm -r
// or renaming a directory).
func (s *Session) clearSubtreeReadStateIn(env execenv.ExecutionEnvironment, path string) {
	abs := resolvePathIn(env, path)
	if abs == "" {
		return
	}
	s.readFilesMu.Lock()
	defer s.readFilesMu.Unlock()
	s.readHistory.DropSubtree(abs)
}

func (s *Session) trackFileChange(path string, deleted bool) {
	abs := s.resolveFilePath(path)
	if deleted {
		s.readFilesMu.Lock()
		s.readHistory.RecordDelete(abs)
		s.readFilesMu.Unlock()
		return
	}
	stamp, ok := statReadStamp(abs)
	s.readFilesMu.Lock()
	s.readHistory.RecordWrite(abs, stamp, ok)
	s.readFilesMu.Unlock()
}

// patchFileState compares path's current on-disk stamp against the session's
// last recorded read/write stamp.
func (s *Session) patchFileState(path string) tool.PatchFileState {
	abs := s.resolveFilePath(path)
	s.readFilesMu.RLock()
	recorded, seen := s.readHistory.Stamp(abs)
	s.readFilesMu.RUnlock()
	if !seen {
		return tool.PatchFileStateUnknown
	}
	if current, ok := statReadStamp(abs); ok && readhistory.SameStamp(recorded, current) {
		return tool.PatchFileStateUnchanged
	}
	return tool.PatchFileStateChanged
}

// readBeforeWriteWarning returns a warning string if the file exists but hasn't
// been read in this session. Returns "" for new files or previously-read files.
func (s *Session) readBeforeWriteWarning(path string) string {
	return s.readBeforeWriteWarningIn(s.currentEnv(), path)
}

func (s *Session) readBeforeWriteWarningIn(env execenv.ExecutionEnvironment, path string) string {
	// New file creation is exempt from the warning.
	if s.wasFileReadIn(env, path) || !env.FileExists(path) {
		return ""
	}
	return readBeforeWriteWarningMsg
}

func (s *Session) resolveFilePath(path string) string { return resolvePathIn(s.currentEnv(), path) }

func resolvePathIn(env execenv.ExecutionEnvironment, path string) string {
	return filetool.ResolvePathIn(env, path)
}

// readFilePath returns the resolved path a read_file call names, or false when
// the call's arguments do not name a path.
func (s *Session) readFilePath(call []byte) (string, bool) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	if json.Unmarshal(call, &args) != nil {
		return "", false
	}
	if args.FilePath == "" {
		return "", false
	}
	return s.resolveFilePath(args.FilePath), true
}

// statReadStamp stats path on the host filesystem. That is the file the read
// sees only because LocalExecutionEnvironment is the sole ExecutionEnvironment;
// an environment whose files live elsewhere must not reuse this stat.
func statReadStamp(path string) (readhistory.Stamp, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return readhistory.Stamp{}, false
	}
	return readhistory.Stamp{Size: info.Size(), ModTime: info.ModTime()}, true
}

// noteReadFileRepeat marks a successful read_file result as unchanged when a
// range the session already read covers the range this read returned from a
// file whose size and mtime still match, then records this read. before is the
// file's stamp taken ahead of the read, so a write racing the read invalidates
// the next compare instead of being hidden by it. A covered read always keeps
// its full content.
func (s *Session) noteReadFileRepeat(path string, before readhistory.Stamp, res *tool.ExecResult) {
	if !readhistory.ComparableReadResult(res) {
		s.readFilesMu.Lock()
		s.readHistory.SetStamp(path, before)
		s.readFilesMu.Unlock()
		return
	}
	s.mu.Lock()
	turn := s.totalRounds
	s.mu.Unlock()

	read := readhistory.ReadFromResult(res)

	s.readFilesMu.Lock()
	unchanged, note := s.readHistory.NoteRead(path, before, turn, read)
	s.readFilesMu.Unlock()
	res.UnchangedSinceTurn = unchanged
	res.Output += note
}

// clearPriorReads forgets every range read before the current uncompacted
// window. It deliberately leaves the read markers and stamps alone: the
// read-before-write guard is about what the session has seen, not what its
// context still holds.
func (s *Session) clearPriorReads() {
	s.readFilesMu.Lock()
	s.readHistory.ClearSpans()
	s.readFilesMu.Unlock()
}

func callIDFromContext(ctx context.Context) string {
	callID, _ := ctx.Value(ctxToolCallID).(string)
	return callID
}

// Client-authored steering stays queued for the next wake. Daemon entries
// with images also stay queued; the terminal inbox delivers only their text.
func drainCommunicateInbox(deps *toolDeps) ([]string, map[int][]string) {
	drained := deps.drainSteering()
	inbox := make([]string, 0, len(drained))
	var deferred []steeringMessage
	var keys map[int][]string
	for _, msg := range drained {
		if strings.TrimSpace(msg.Text) != "" {
			if len(msg.SchemaDisclosureKeys) > 0 {
				if keys == nil {
					keys = make(map[int][]string)
				}
				keys[len(inbox)] = msg.SchemaDisclosureKeys
			}
			inbox = append(inbox, msg.Text)
		}
		if len(msg.Images) > 0 {
			deferred = append(deferred, msg)
		}
	}
	deps.prependSteering(deferred)
	return inbox, keys
}

type communicateEntryKindKey struct{}

// communicateCompanion carries the round's assistant prose when the round also
// called communicate quietly. claimed keeps a second quiet call in the same
// round from recording the prose twice.
type communicateCompanion struct {
	text    string
	claimed atomic.Bool
}

type communicateCompanionKey struct{}

// claim returns the companion prose once, or "" when it was already claimed.
func (c *communicateCompanion) claim() string {
	if c == nil || !c.claimed.CompareAndSwap(false, true) {
		return ""
	}
	return c.text
}

func (s *Session) canQuietlyYield(ctx context.Context) error {
	kind, _ := ctx.Value(communicateEntryKindKey{}).(EntryKind)
	if !s.reportsToParent() {
		if kind == EntryNotification || s.communicatedUnblocked() {
			return nil
		}
		if s.cfg.TurnEndsProcess {
			work, err := s.hasOneShotWakeableWork()
			if err != nil || work {
				return err
			}
			return s.oneShotNoWakeRefusal()
		}
		if s.hasWakeableWork() {
			return nil
		}
		return fmt.Errorf("nothing can wake this turn. Start the work or arm a wake source before yielding, or report the result with `%s` (next=\"send_and_end_turn\", content and any required output)", s.resultToolName())
	}
	if s.communicatedUnblocked() || ctx.Value(keepingDelegateReportKey{}) == s {
		return nil
	}
	lease, leased := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	if leased && s.delegateController != nil {
		switch kind {
		case EntryDelegateAttention:
			eligible, err := s.delegateController.canRecordAttentionNoAction(lease)
			if err != nil || eligible {
				return err
			}
		case EntryNotification:
			// The same input can consume another notification after an
			// attention-only acknowledgement. The lease still owns that verdict.
			decision, err := s.delegateController.completionDecision(lease)
			if err != nil || decision != children.NeedsNudge {
				return err
			}
		default:
			decision, err := s.delegateController.completionDecision(lease)
			if err != nil || decision == children.UseExistingTerminal {
				return err
			}
		}
	}
	if work, err := s.subagentHasDrainableWork(); work || err != nil {
		return err
	}
	if s.cfg.TurnEndsProcess {
		return s.oneShotNoWakeRefusal()
	}
	return fmt.Errorf("nothing can wake this turn, and you have not sent your report yet. Start the work, or report the result with `%s` (next=\"send_and_end_turn\", content and any required output)", s.resultToolName())
}

func (s *Session) oneShotNoWakeRefusal() error {
	return fmt.Errorf("nothing can wake this turn. Start the needed work, or report the result and any pending handoff with `%s(next=\"send_and_end_turn\", content=\"...\")`, including any required `output`", s.resultToolName())
}

const (
	// The update is in the parent's transcript as attention.
	delegateUpdateDelivered = "delivered"
	// The update is durable in the delegate's journal and reaches the parent
	// without anyone acting: the parent holds it for its next model boundary,
	// or an earlier delivery of the same delegate is ahead of it.
	delegateUpdateQueued = "queued"
	// The journal refused the update; the message stays in the delegate's
	// own transcript only.
	delegateUpdateNotDelivered = "not_delivered"
)

// postDelegateUpdate hands a delegate's communicate(next="send_and_continue") message
// to its parent as an update. It returns nil for a root, whose send_and_continue
// message is a checkpoint for its human partner and goes nowhere else.
func (s *Session) postDelegateUpdate(ctx context.Context, message string) *toolexec.DelegateUpdateDelivery {
	if !s.reportsToParent() {
		return nil
	}
	if s.delegateController == nil || s.owningDelegateID == "" {
		return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateNotDelivered, Reason: "this session has no route to a parent agent"}
	}
	actor, err := s.delegateActor(ctx)
	if err != nil {
		return notDeliveredUpdate(err)
	}
	// The parent's turn that consumes the update adopts this turn's lineage
	// plus the update itself, so what the parent does in reply is known to
	// descend from this session's message. The controller registers it while
	// queueing the delivery, so the cause exists before the update is visible.
	deliveryID, plans, err := s.delegateController.PostUpdate(actor, message, delegateCause{
		sessionID: s.id,
		lineage:   s.activeCausalProvenance(),
	})
	if err != nil {
		return notDeliveredUpdate(err)
	}
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		// The update is durable in the journal. A delivery that failed stays
		// pending there, and executeDelegateMutationPlans has queued the
		// journal's pending heads and the rest of its queue for retry.
		s.emit(delivery.WarningDataFromError("deliver delegate update", err))
	}
	// A missing aggregate reads as not pending: it cannot occur while the run
	// that just posted is open.
	if s.delegateController.deliveryPending(s.owningDelegateID, deliveryID) {
		return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateQueued}
	}
	return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateDelivered}
}

// notDeliveredUpdate says, for the delegate's model, why its update was
// refused.
func notDeliveredUpdate(err error) *toolexec.DelegateUpdateDelivery {
	reason := "it could not be recorded: " + err.Error()
	switch {
	case errors.Is(err, errDelegateStaleLease):
		reason = "this run of yours is no longer the current one"
	case errors.Is(err, errDelegateTargetBusy), errors.Is(err, errDelegateNotControllable), errors.Is(err, ErrRetirementUnavailable):
		reason = "you are stopping or finishing, or this run can no longer report to your parent"
	}
	return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateNotDelivered, Reason: reason}
}

func stageLiveToolResultParts(s *Session, results []tool.ExecResult, parts []llm.ContentPart) []llm.ContentPart {
	if s == nil {
		return parts
	}
	liveParts, staged := toolexec.StageLiveToolResultParts(results, parts)
	if len(staged) > 0 {
		s.mu.Lock()
		if s.pendingToolPreviews == nil {
			s.pendingToolPreviews = staged
		} else {
			maps.Copy(s.pendingToolPreviews, staged)
		}
		s.mu.Unlock()
	}
	return liveParts
}

func (s *Session) retainToolArtifact(res *tool.ExecResult) string {
	if res == nil || !res.Truncated {
		return ""
	}
	if res.ArtifactRetentionHandled {
		return res.PreRetainedArtifactRef
	}
	// A nil store is the degraded session: its retention is unavailable for the
	// same reason a failed Put is, so both take the same tail.
	ref, err := s.putArtifact(res.RecoverableOutput)
	if err != nil {
		res.Output += "\n[retention_failed: full output could not be retained]"
		return ""
	}
	hint := ""
	if s.reg != nil && s.reg.Get("run_code") != nil {
		hint = "\nOr analyze in run_code: await artifacts.search(\"" + ref + "\", \"<pattern>\", { limit, contextLines })"
	}
	res.Output += "\n" + toolexec.ArtifactTranscriptFooter(ref) + hint
	return ref
}

// putArtifact stores recoverable output, reporting a degraded session (no
// store) as the same failure a missing store produces on write.
func (s *Session) putArtifact(data string) (string, error) {
	if s.artifactStore == nil {
		return "", artifactstore.ErrExpired
	}
	return s.artifactStore.Put([]byte(data))
}

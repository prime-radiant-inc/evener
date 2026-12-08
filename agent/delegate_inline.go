package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const inlineTeardownTimeout = 30 * time.Second

// errCodeWorkerHeadroomExhausted is returned when a recursive child carrying
// run_code cannot reserve a descendant worker slot in the root code worker pool.
var errCodeWorkerHeadroomExhausted = errors.New("code worker pool headroom exhausted for recursive child delegate")

type ctxInlineDelegateSpecKey struct{}

type ctxInlineDelegateSendSpecKey struct{}

type inlineDelegateSendSpec struct {
	waitMS      int
	cellID      string
	outerCallID string
	onCommitted func(delegateID string, generation uint64, waiter *delegateInlineWaiter, child *Session)
	result      *sendMessageResult
}

type inlineDelegateCreateSpec struct {
	outerCallID string
	cellID      string
	tools       []string
	childBudget *codemode.RootCodeBudget
	handle      *InlineDelegateHandle
}

// inlineDelegateArgs configures one cell-owned inline delegate launch via
// runInlineDelegate / agents.run / agents.spawn.
type inlineDelegateArgs struct {
	Prompt              string
	AgentType           string
	Model               string
	ReasoningEffort     string
	DelegationAllowance *int
	Schema              map[string]any
	Budget              *codemode.BridgeAgentBudget
	Isolation           string
	Tools               []string
	Sandbox             string
	TimeoutMS           int
	Intent              string
	Phase               string
	OnHookStop          func(reason string)
}

// InlineDelegateHandle identifies one launched InlineOnly child delegate owned
// by a run_code cell. Value copies share the underlying synchronization state.
type InlineDelegateHandle struct {
	DelegateID     string
	ChildSessionID string
	Generation     uint64
	AgentType      string
	Model          string
	TranscriptRef  string
	ArtifactsDir   string
	Isolation      string
	WorktreePath   string
	OuterCallID    string
	CellID         string
	Intent         string
	Phase          string
	StartedAt      time.Time
	Deadline       time.Time
	HasSchema      bool

	state *inlineDelegateState
}

type inlineDelegateState struct {
	mu              sync.Mutex
	waiter          *delegateInlineWaiter
	releaseCodeSlot func()
	childSession    *Session
	settled         bool
	stopped         bool
	aborted         bool
	waiting         bool
	result          codemode.BridgeAgentResult
	hasResult       bool
	commits         []*delegateToolResultCommit
	preservedWT     string
	hookStopped     bool
	hookStopReason  string
}

func (st *inlineDelegateState) releaseSlotOnce() {
	if st == nil {
		return
	}
	st.mu.Lock()
	rel := st.releaseCodeSlot
	st.releaseCodeSlot = nil
	st.mu.Unlock()
	if rel != nil {
		rel()
	}
}

// forwardInlineDelegateProgress checks whether s's active delegate generation
// is InlineOnly; when so, it emits a concise progress activity event to the
// owning cell and returns true so communicate(next="send_and_continue") skips
// deps.postDelegateUpdate without touching PendingDeliveries or waking parent L1.
func (s *Session) forwardInlineDelegateProgress(ctx context.Context, message string) bool {
	if s == nil || !s.reportsToParent() || s.delegateController == nil || s.owningDelegateID == "" {
		return false
	}
	actor, err := s.delegateActor(ctx)
	if err != nil || actor.lease == nil {
		return false
	}
	owner, cellID, outerCallID, inlineOnly := s.delegateController.inlineGenerationOwner(*actor.lease)
	if !inlineOnly {
		return false
	}
	if owner != nil {
		owner.emitCodeCallActivity(events.CodeCallActivityData{
			OuterCallID:    outerCallID,
			InnerCallID:    actor.lease.delegateID,
			CellID:         cellID,
			Kind:           "agent",
			Name:           actor.lease.delegateID,
			Intent:         appwire.Excerpt(strings.TrimSpace(message), appwire.MaxIntentRunes),
			Status:         "progress",
			LaunchedHandle: actor.lease.delegateID,
		})
	}
	return true
}

// runInlineDelegateWithOuterCtx authorizes and starts one InlineOnly
// cell-owned child delegate strictly through the authorized local ordinary
// branch of canonical delegate dispatch (PreToolUse/PostToolUse hooks,
// PreValidate, hub-only Manager refusal), validating opts.schema with
// CompileUntrustedJSONSchema, holding the shared codeEnvBarrier across
// environment selection, reserving descendant code worker headroom, and
// attaching RegisterInlineWaiter before CommitStart.
func (s *Session) runInlineDelegateWithOuterCtx(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, args inlineDelegateArgs) (InlineDelegateHandle, error) {
	if s == nil {
		return InlineDelegateHandle{}, codemode.ErrAgentsUnavailable
	}
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if cellCtx == nil {
		cellCtx = outerTurnCtx
	}
	if s.isToolHookStopped() {
		return InlineDelegateHandle{}, errors.New("inline delegate fenced after post-tool hook requested stop")
	}
	if err := s.abortIfClosing(outerTurnCtx); err != nil {
		return InlineDelegateHandle{}, err
	}
	if err := cellCtx.Err(); err != nil {
		return InlineDelegateHandle{}, err
	}
	if s.reg == nil || s.reg.Get("delegate") == nil {
		return InlineDelegateHandle{}, codemode.ErrAgentsUnavailable
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return InlineDelegateHandle{}, errors.New("invalid_request: prompt is required")
	}
	if len(args.Schema) > 0 {
		rawSchema, err := json.Marshal(args.Schema)
		if err != nil {
			return InlineDelegateHandle{}, fmt.Errorf("invalid_request: marshal schema: %w", err)
		}
		if _, err := llm.CompileUntrustedJSONSchema("inline://agent-schema", rawSchema); err != nil {
			return InlineDelegateHandle{}, fmt.Errorf("invalid_request: schema: %w", err)
		}
	}
	if err := s.admitToolExecution(outerTurnCtx); err != nil {
		return InlineDelegateHandle{}, err
	}

	// Acquire shared read side of codeEnvBarrier while launching so concurrent
	// manage_worktree swaps settle before child environment selection runs.
	releaseEnvBarrier, err := s.acquireCodeEnvReadBarrier(cellCtx)
	if err != nil {
		return InlineDelegateHandle{}, err
	}
	defer releaseEnvBarrier()

	delegateMap := map[string]any{
		"prompt": args.Prompt,
	}
	// Default omitted (or explicit "default") agent_type by omitting the field
	// so canonical schema validation accepts it and describe() resolves "default"
	// with the parent's full tool/MCP/sandbox ceiling including run_code.
	agentType := strings.TrimSpace(args.AgentType)
	if agentType != "" && agentType != "default" {
		delegateMap["agent_type"] = agentType
	}
	if v := strings.TrimSpace(args.Model); v != "" {
		delegateMap["model"] = v
	}
	if v := strings.TrimSpace(args.ReasoningEffort); v != "" {
		delegateMap["reasoning_effort"] = v
	}
	if args.DelegationAllowance != nil {
		delegateMap["delegation_allowance"] = *args.DelegationAllowance
	}
	if len(args.Schema) > 0 {
		delegateMap["result_schema"] = args.Schema
	}
	if v := strings.TrimSpace(args.Isolation); v != "" {
		delegateMap["isolation"] = v
	}
	if v := strings.TrimSpace(args.Sandbox); v != "" {
		delegateMap["sandbox"] = v
	}
	if v := strings.TrimSpace(args.Intent); v != "" {
		delegateMap["intent"] = v
	}

	rawArgs, err := json.Marshal(delegateMap)
	if err != nil {
		return InlineDelegateHandle{}, fmt.Errorf("invalid_request: marshal delegate args: %w", err)
	}
	innerCallID := "code-agent-" + ulid.Make().String()
	call := llm.ToolCallData{
		ID:        innerCallID,
		Name:      "delegate",
		Type:      "function",
		Arguments: rawArgs,
	}
	prep := prepareResult{Call: call}

	var childBudget *codemode.RootCodeBudget
	if args.Budget != nil {
		bCfg := codemode.BudgetConfig{
			MaxTokens:     args.Budget.MaxTokens,
			MaxLLMQueries: args.Budget.MaxLLMQueries,
			MaxAgentRuns:  args.Budget.MaxAgentRuns,
			Clock:         s.sclock(),
		}
		if args.Budget.WallclockMS > 0 {
			bCfg.Deadline = s.sclock().Now().Add(time.Duration(args.Budget.WallclockMS) * time.Millisecond)
		}
		if parentBudget := s.effectiveRootCodeBudget(cellCtx); parentBudget != nil {
			childBudget = parentBudget.Child(bCfg)
		} else {
			childBudget = codemode.NewRootCodeBudget(bCfg)
		}
	}

	spec := &inlineDelegateCreateSpec{
		outerCallID: outerCallID,
		cellID:      cellID,
		tools:       slices.Clone(args.Tools),
		childBudget: childBudget,
	}
	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)
	dispatchCtx = context.WithValue(dispatchCtx, ctxInlineDelegateSpecKey{}, spec)

	if early, _ := s.runPreToolHooks(dispatchCtx, &call, prep); early != nil {
		if early.Err != nil {
			return InlineDelegateHandle{}, early.Err
		}
		return InlineDelegateHandle{}, errors.New(early.Output)
	}

	res := s.dispatchToolCall(dispatchCtx, call, false)
	earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, res)
	if earlyPost != nil {
		res = *earlyPost
	}

	if res.IsError {
		if hookStopped && args.OnHookStop != nil {
			args.OnHookStop(hookStopReason)
		}
		if res.Err != nil {
			return InlineDelegateHandle{}, res.Err
		}
		return InlineDelegateHandle{}, errors.New(res.Output)
	}
	if spec.handle == nil {
		if hookStopped && args.OnHookStop != nil {
			args.OnHookStop(hookStopReason)
		}
		return InlineDelegateHandle{}, errors.New("inline delegate launch did not produce a handle")
	}

	handle := *spec.handle
	handle.Intent = strings.TrimSpace(args.Intent)
	if handle.Intent == "" {
		handle.Intent = appwire.Excerpt(strings.TrimSpace(args.Prompt), appwire.MaxIntentRunes)
	}
	handle.Phase = args.Phase
	handle.StartedAt = s.sclock().Now()
	handle.state.mu.Lock()
	handle.state.hookStopped = hookStopped
	handle.state.hookStopReason = hookStopReason
	handle.state.mu.Unlock()
	return handle, nil
}

// sessionCodeAgentHost is the Session's canonical codeAgentHost wired into
// Session.codeAgents for run_code cells.
const maxRememberedClosedHandles = 512

type sessionCodeAgentHost struct {
	session        *Session
	mu             sync.Mutex
	cells          map[string][]*InlineDelegateHandle
	byID           map[string]*InlineDelegateHandle
	tornDown       map[string]bool
	settledHandles map[string]bool
	closedOrder    []string
}

func newSessionCodeAgentHost(s *Session) *sessionCodeAgentHost {
	return &sessionCodeAgentHost{
		session:        s,
		cells:          make(map[string][]*InlineDelegateHandle),
		byID:           make(map[string]*InlineDelegateHandle),
		tornDown:       make(map[string]bool),
		settledHandles: make(map[string]bool),
	}
}

func (h *sessionCodeAgentHost) recordClosedHandleLocked(id string, tornDown bool) {
	if id == "" {
		return
	}
	if tornDown {
		h.tornDown[id] = true
		delete(h.settledHandles, id)
	} else {
		h.settledHandles[id] = true
		delete(h.tornDown, id)
	}
	h.closedOrder = append(h.closedOrder, id)
	for len(h.closedOrder) > maxRememberedClosedHandles {
		oldest := h.closedOrder[0]
		h.closedOrder = h.closedOrder[1:]
		delete(h.tornDown, oldest)
		delete(h.settledHandles, oldest)
	}
}

func (h *sessionCodeAgentHost) missingHandleErrorLocked(id string) error {
	if h.tornDown[id] {
		return fmt.Errorf("inline agent handle %q was stopped when its spawning cell exited; always await handle.wait() inside the same cell or use agents.run() (use agents.send(%q, message) to resume a delegate)", id, id)
	}
	if h.settledHandles[id] {
		return fmt.Errorf("inline agent handle %q already settled in an earlier cell; read its returned result or send a follow-up via agents.send(%q, message)", id, id)
	}
	return fmt.Errorf("unknown inline agent handle %q", id)
}

func inlineArgsFromBridge(req codemode.BridgeAgentRunRequest) inlineDelegateArgs {
	var allowance *int
	if req.DelegationAllowance != nil {
		v := *req.DelegationAllowance
		allowance = &v
	}
	var budget *codemode.BridgeAgentBudget
	if req.Budget != nil {
		cp := *req.Budget
		budget = &cp
	}
	return inlineDelegateArgs{
		Prompt:              req.Prompt,
		AgentType:           req.AgentType,
		Model:               req.Model,
		ReasoningEffort:     req.ReasoningEffort,
		DelegationAllowance: allowance,
		Schema:              req.Schema,
		Budget:              budget,
		Isolation:           req.Isolation,
		Tools:               slices.Clone(req.Tools),
		Sandbox:             req.Sandbox,
		TimeoutMS:           req.TimeoutMS,
		Intent:              req.Intent,
		Phase:               req.Phase,
		OnHookStop:          req.OnHookStop,
	}
}

func (h *sessionCodeAgentHost) Send(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error) {
	s := h.session
	if s == nil {
		return codemode.BridgeAgentResult{}, codemode.ErrAgentsUnavailable
	}
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if cellCtx == nil {
		cellCtx = outerTurnCtx
	}
	if s.isToolHookStopped() {
		return codemode.BridgeAgentResult{}, errors.New("inline delegate send fenced after post-tool hook requested stop")
	}
	if err := s.abortIfClosing(outerTurnCtx); err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	if err := cellCtx.Err(); err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	if s.reg == nil || s.reg.Get("delegate_send") == nil {
		return codemode.BridgeAgentResult{}, codemode.ErrAgentsUnavailable
	}
	target := strings.TrimSpace(req.DelegateID)
	message := strings.TrimSpace(req.Message)
	if target == "" || message == "" {
		return codemode.BridgeAgentResult{}, errors.New("invalid_request: delegate_id and message are required")
	}
	if err := s.admitToolExecution(outerTurnCtx); err != nil {
		return codemode.BridgeAgentResult{}, err
	}

	// Flush any already-delivered prior-generation commits for target queued
	// under this same run_code call so target's next generation is not blocked
	// behind its own previous head delivery.
	if err := s.flushQueuedDelegateDeliveryCommitsFor(outerCallID, target); err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	h.mu.Lock()
	if prev := h.byID[target]; prev != nil && prev.state != nil {
		prev.state.mu.Lock()
		prev.state.commits = nil
		prev.state.mu.Unlock()
	}
	h.mu.Unlock()

	waitMS := codemode.MaxTimeoutMS
	if req.TimeoutMS > 0 {
		waitMS = min(req.TimeoutMS, codemode.MaxTimeoutMS)
	}
	intent := strings.TrimSpace(req.Intent)
	if intent == "" {
		intent = appwire.Excerpt(message, appwire.MaxIntentRunes)
	}
	sendMap := map[string]any{
		"to":          target,
		"message":     message,
		"max_wait_ms": 1,
		"intent":      intent,
	}
	rawArgs, err := json.Marshal(sendMap)
	if err != nil {
		return codemode.BridgeAgentResult{}, fmt.Errorf("invalid_request: marshal delegate_send args: %w", err)
	}
	innerCallID := "code-agent-send-" + ulid.Make().String()
	call := llm.ToolCallData{
		ID:        innerCallID,
		Name:      "delegate_send",
		Type:      "function",
		Arguments: rawArgs,
	}
	prep := prepareResult{Call: call}

	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)
	var sendHandle *InlineDelegateHandle
	sendSpec := &inlineDelegateSendSpec{
		waitMS:      waitMS,
		cellID:      cellID,
		outerCallID: outerCallID,
		onCommitted: func(delegateID string, generation uint64, waiter *delegateInlineWaiter, child *Session) {
			handle := &InlineDelegateHandle{
				DelegateID:  delegateID,
				Generation:  generation,
				OuterCallID: outerCallID,
				CellID:      cellID,
				Intent:      intent,
				Phase:       req.Phase,
				StartedAt:   s.sclock().Now(),
				state: &inlineDelegateState{
					waiter:       waiter,
					childSession: child,
				},
			}
			if child != nil {
				handle.ChildSessionID = child.ID()
			}
			h.mu.Lock()
			if prev := h.byID[delegateID]; prev != nil {
				handle.HasSchema = prev.HasSchema
				handle.Isolation = prev.Isolation
				handle.WorktreePath = prev.WorktreePath
				if handle.ChildSessionID == "" {
					handle.ChildSessionID = prev.ChildSessionID
				}
			}
			h.byID[delegateID] = handle
			h.cells[cellID] = append(h.cells[cellID], handle)
			sendHandle = handle
			h.mu.Unlock()
		},
	}
	dispatchCtx = context.WithValue(dispatchCtx, ctxInlineDelegateSendSpecKey{}, sendSpec)

	if early, _ := s.runPreToolHooks(dispatchCtx, &call, prep); early != nil {
		if early.Err != nil {
			return codemode.BridgeAgentResult{}, early.Err
		}
		return codemode.BridgeAgentResult{}, errors.New(early.Output)
	}

	startedAt := s.sclock().Now()
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    outerCallID,
		InnerCallID:    innerCallID,
		CellID:         cellID,
		Kind:           "agent",
		Name:           target,
		Intent:         intent,
		Phase:          req.Phase,
		Status:         "started",
		LaunchedHandle: target,
	})

	res := s.dispatchToolCall(dispatchCtx, call, false)
	earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, res)
	if earlyPost != nil {
		res = *earlyPost
	}
	durMS := max(s.sclock().Now().Sub(startedAt).Milliseconds(), 0)

	if res.IsError {
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		errMsg := res.Output
		if res.Err != nil {
			errMsg = res.Err.Error()
		}
		s.emitCodeCallActivity(events.CodeCallActivityData{
			OuterCallID:    outerCallID,
			InnerCallID:    innerCallID,
			CellID:         cellID,
			Kind:           "agent",
			Name:           target,
			Intent:         intent,
			Phase:          req.Phase,
			Status:         "error",
			DurationMS:     durMS,
			Error:          appwire.Excerpt(errMsg, appwire.MaxIntentRunes),
			LaunchedHandle: target,
		})
		if res.Err != nil {
			return codemode.BridgeAgentResult{}, res.Err
		}
		return codemode.BridgeAgentResult{}, errors.New(res.Output)
	}

	var sendState delegateSendResult
	if len(res.ToolState) == 0 || json.Unmarshal(res.ToolState, &sendState) != nil {
		return codemode.BridgeAgentResult{}, errors.New("inline delegate send did not return structured state")
	}
	if sendState.TimedOut {
		err := context.DeadlineExceeded
		s.emitCodeCallActivity(events.CodeCallActivityData{
			OuterCallID:    outerCallID,
			InnerCallID:    innerCallID,
			CellID:         cellID,
			Kind:           "agent",
			Name:           target,
			Intent:         intent,
			Phase:          req.Phase,
			Status:         "error",
			DurationMS:     durMS,
			Error:          err.Error(),
			LaunchedHandle: target,
		})
		return codemode.BridgeAgentResult{}, err
	}
	if sendHandle != nil && sendHandle.state != nil {
		sendHandle.state.mu.Lock()
		sendHandle.state.settled = true
		sendHandle.state.mu.Unlock()
	}

	var childSessionID string
	var hasSchema bool
	var mutated bool
	h.mu.Lock()
	if prev := h.byID[target]; prev != nil {
		childSessionID = prev.ChildSessionID
		hasSchema = prev.HasSchema
		if prev.state != nil {
			prev.state.mu.Lock()
			if prev.state.childSession != nil && prev.state.childSession.hasMutated.Load() {
				mutated = true
			}
			prev.state.mu.Unlock()
		}
	}
	h.mu.Unlock()

	out := codemode.BridgeAgentResult{
		DelegateID:     sendState.DelegateID,
		ChildSessionID: childSessionID,
		AgentType:      sendState.AgentType,
		Model:          sendState.ResolvedModel,
		Status:         sendState.Status,
		TranscriptRef:  sendState.TranscriptRef,
		Warnings:       slices.Clone(sendState.Warnings),
		DurationMS:     durMS,
	}
	if out.DelegateID == "" {
		out.DelegateID = target
	}
	if sendState.Output != nil {
		out.Text = *sendState.Output
	}
	if sendState.Worktree != nil {
		out.Worktree = sendState.Worktree.Path
		if sendState.Worktree.Dirty || sendState.Worktree.Ahead > 0 {
			mutated = true
		}
	}
	var srSource delegatestore.StructuredResultSource
	if sendSpec.result != nil {
		srSource = sendSpec.result.StructuredResultSource
	}
	if sendState.StructuredResult != nil {
		out.Data = unwrapInlineStructuredData(sendState.StructuredResult, srSource)
	}
	if sendState.StructuredResultValid != nil {
		out.StructuredValid = *sendState.StructuredResultValid
	} else if !hasSchema && out.Data != nil {
		out.StructuredValid = true
	}
	if sendState.CumulativeUsage != nil {
		out.Usage = usageFromCumulative(sendState.CumulativeUsage)
	}
	out.Record = &schema.CodeAgentCallRecord{
		DelegateID:     out.DelegateID,
		ChildSessionID: out.ChildSessionID,
		AgentType:      out.AgentType,
		Model:          out.Model,
		Intent:         intent,
		Phase:          req.Phase,
		Status:         out.Status,
		TranscriptRef:  out.TranscriptRef,
		Worktree:       out.Worktree,
		Mutated:        mutated,
		DurationMS:     durMS,
	}

	endStatus := "completed"
	endErr := ""
	if out.Status != string(jobstore.StatusCompleted) {
		endStatus = "error"
		endErr = appwire.Excerpt(out.Text, appwire.MaxIntentRunes)
	}
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    outerCallID,
		InnerCallID:    innerCallID,
		CellID:         cellID,
		Kind:           "agent",
		Name:           out.DelegateID,
		Intent:         intent,
		Phase:          req.Phase,
		Status:         endStatus,
		DurationMS:     durMS,
		Error:          endErr,
		LaunchedHandle: out.DelegateID,
	})
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
	}
	return out, nil
}

func (h *sessionCodeAgentHost) Spawn(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error) {
	handle, err := h.session.runInlineDelegateWithOuterCtx(ctx, outerTurnCtx, outerCallID, cellID, inlineArgsFromBridge(req))
	if err != nil {
		return codemode.BridgeAgentSpawnResult{}, err
	}
	stored := handle
	if req.TimeoutMS > 0 {
		stored.Deadline = h.session.sclock().Now().Add(time.Duration(req.TimeoutMS) * time.Millisecond)
	}
	h.mu.Lock()
	h.cells[cellID] = append(h.cells[cellID], &stored)
	h.byID[stored.DelegateID] = &stored
	h.mu.Unlock()

	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    outerCallID,
		InnerCallID:    stored.DelegateID,
		CellID:         cellID,
		Kind:           "agent",
		Name:           stored.AgentType,
		Intent:         stored.Intent,
		Phase:          stored.Phase,
		Status:         "started",
		LaunchedHandle: stored.DelegateID,
	})
	var hookStopped bool
	var hookStopReason string
	if stored.state != nil {
		stored.state.mu.Lock()
		hookStopped = stored.state.hookStopped
		hookStopReason = stored.state.hookStopReason
		stored.state.mu.Unlock()
	}
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
	}
	return codemode.BridgeAgentSpawnResult{
		ID:            stored.DelegateID,
		TranscriptRef: stored.TranscriptRef,
	}, nil
}

func (h *sessionCodeAgentHost) Run(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error) {
	spawned, err := h.Spawn(ctx, outerTurnCtx, outerCallID, cellID, req)
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	return h.Wait(ctx, spawned.ID)
}

func (h *sessionCodeAgentHost) Wait(ctx context.Context, id string) (codemode.BridgeAgentResult, error) {
	id = strings.TrimSpace(id)
	h.mu.Lock()
	handle := h.byID[id]
	var missingErr error
	if handle == nil || handle.state == nil {
		missingErr = h.missingHandleErrorLocked(id)
	}
	h.mu.Unlock()
	if missingErr != nil {
		return codemode.BridgeAgentResult{}, missingErr
	}
	st := handle.state
	st.mu.Lock()
	if st.hasResult {
		res := st.result
		st.mu.Unlock()
		return res, nil
	}
	if st.stopped || st.aborted {
		st.mu.Unlock()
		return codemode.BridgeAgentResult{}, context.Canceled
	}
	waiter := st.waiter
	st.waiting = true
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		st.waiting = false
		st.mu.Unlock()
	}()

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	var cancel context.CancelFunc
	if !handle.Deadline.IsZero() {
		waitCtx, cancel = context.WithDeadline(waitCtx, handle.Deadline)
		defer cancel()
	}

	resolution := h.session.delegateController.waitForDelegateInline(waitCtx, waiter)
	if resolution.fallback || resolution.packet == nil {
		// Abort any racing commit that arrived on a fallback resolution so it
		// never lingers in c.deliveries.
		abortResolutionCommits(resolution)
		if !handle.Deadline.IsZero() && errors.Is(waitCtx.Err(), context.DeadlineExceeded) && (ctx == nil || ctx.Err() == nil) {
			if _, stopErr := h.Stop(context.WithoutCancel(waitCtx), handle.DelegateID); stopErr != nil {
				h.reportTeardownStopError(handle, stopErr)
			}
			return codemode.BridgeAgentResult{}, context.DeadlineExceeded
		}
		if ctx != nil && ctx.Err() != nil {
			return codemode.BridgeAgentResult{}, ctx.Err()
		}
		return codemode.BridgeAgentResult{}, context.Canceled
	}

	// Queue all settled inline commits (earlier oldest-first, then current)
	// under outerCallID so appendToolResults acknowledges them atomically with
	// the persisted outer run_code turn.
	var queued []*delegateToolResultCommit
	for _, earlier := range resolution.earlier {
		if earlier.commit != nil {
			queued = append(queued, earlier.commit)
		}
	}
	if resolution.commit != nil {
		queued = append(queued, resolution.commit)
	}

	st.mu.Lock()
	if st.stopped || st.aborted {
		// Teardown or Stop won the race while we were awaiting the resolution.
		st.mu.Unlock()
		for _, commit := range queued {
			if commit != nil {
				_, _ = commit.Complete(false)
			}
		}
		h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
		return codemode.BridgeAgentResult{}, context.Canceled
	}
	for _, commit := range queued {
		h.session.queueDelegateDeliveryCommit(handle.OuterCallID, commit)
	}
	st.commits = append(st.commits, queued...)
	st.settled = true
	childSess := st.childSession
	st.mu.Unlock()
	st.releaseSlotOnce()

	res := h.buildBridgeAgentResult(handle, *resolution.packet, childSess)
	st.mu.Lock()
	st.result = res
	st.hasResult = true
	st.mu.Unlock()

	endStatus := "completed"
	endErr := ""
	if res.Status != string(jobstore.StatusCompleted) {
		endStatus = "error"
		endErr = appwire.Excerpt(res.Text, appwire.MaxIntentRunes)
	}
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    handle.OuterCallID,
		InnerCallID:    handle.DelegateID,
		CellID:         handle.CellID,
		Kind:           "agent",
		Name:           handle.AgentType,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         endStatus,
		DurationMS:     res.DurationMS,
		Error:          endErr,
		LaunchedHandle: handle.DelegateID,
	})
	return res, nil
}

func (h *sessionCodeAgentHost) Stop(ctx context.Context, id string) (any, error) {
	id = strings.TrimSpace(id)
	h.mu.Lock()
	handle := h.byID[id]
	var missingErr error
	if handle == nil || handle.state == nil {
		missingErr = h.missingHandleErrorLocked(id)
	}
	h.mu.Unlock()
	if missingErr != nil {
		return nil, missingErr
	}
	if ctx == nil {
		ctx = context.Background()
	}
	teardownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inlineTeardownTimeout)
	defer cancel()

	handle.state.mu.Lock()
	handle.state.stopped = true
	handle.state.aborted = true
	handle.state.mu.Unlock()

	h.withdrawAndAbortHandle(handle)
	stale, stopErr := h.stopHandleGeneration(teardownCtx, handle)
	if stopErr != nil {
		return nil, stopErr
	}
	worktreeInfo := ""
	if !stale && handle.Isolation == "worktree" {
		worktreeInfo = h.session.disposeAbortedInlineWorktree(teardownCtx, handle.DelegateID)
	}
	out := map[string]any{
		"delegate_id": handle.DelegateID,
		"status":      "stopped",
	}
	if stale {
		out["status"] = "generation_superseded"
	}
	if worktreeInfo != "" {
		out["worktree"] = worktreeInfo
	}
	return out, nil
}

// TeardownCell partitions cell-owned children into already-settled vs
// in-flight/aborted:
//   - Settled children keep their queued outerCallID commits intact for
//     appendToolResults and retain completed worktrees.
//   - Aborted/in-flight children first withdraw pending inline waiters and abort
//     their own queued commits BEFORE invoking generation-fenced stops
//     (preventing stop.deliveries self-deadlock), then serialize stops across
//     the single c.stop slot via StopSubtreeGeneration, then safely release
//     idle resident sessions and dispose unchanged worktrees while preserving
//     dirty/ahead lanes.
func (h *sessionCodeAgentHost) TeardownCell(ctx context.Context, _ string, cellID string) []string {
	h.mu.Lock()
	handles := h.cells[cellID]
	delete(h.cells, cellID)
	for _, handle := range handles {
		if handle != nil {
			delete(h.byID, handle.DelegateID)
		}
	}
	h.mu.Unlock()
	if len(handles) == 0 {
		return nil
	}

	var (
		aborted     []*InlineDelegateHandle
		unawaitedID []string
	)
	for _, handle := range handles {
		if handle == nil || handle.state == nil {
			continue
		}
		handle.state.mu.Lock()
		isSettled := handle.state.settled && !handle.state.stopped && !handle.state.aborted
		wasExplicitlyStopped := handle.state.stopped
		if !isSettled {
			handle.state.aborted = true
		}
		handle.state.mu.Unlock()
		if isSettled {
			handle.state.releaseSlotOnce()
			h.mu.Lock()
			h.recordClosedHandleLocked(handle.DelegateID, false)
			h.mu.Unlock()
			continue
		}
		aborted = append(aborted, handle)
		if !wasExplicitlyStopped {
			unawaitedID = append(unawaitedID, handle.DelegateID)
		}
		h.mu.Lock()
		h.recordClosedHandleLocked(handle.DelegateID, true)
		h.mu.Unlock()
	}
	if len(aborted) == 0 {
		return nil
	}

	// Phase 1: withdraw all pending inline waiters AND abort any queued
	// uncompleted commits belonging to aborted children BEFORE invoking stop.
	for _, handle := range aborted {
		h.withdrawAndAbortHandle(handle)
	}

	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	teardownCtx, cancel := context.WithTimeout(baseCtx, inlineTeardownTimeout)
	defer cancel()

	// Phase 2: serialized generation-fenced compare-and-stop across the root
	// controller's single c.stop / c.stopDriver slot.
	skipDispose := make(map[string]bool, len(aborted))
	for _, handle := range aborted {
		stale, err := h.stopHandleGeneration(teardownCtx, handle)
		if err != nil {
			skipDispose[handle.DelegateID] = true
			h.reportTeardownStopError(handle, err)
			continue
		}
		if stale {
			skipDispose[handle.DelegateID] = true
		}
	}

	// Phase 3: safe mid-session worktree disposal for aborted non-stale
	// worktree children (unhook & close resident *Session first, then safely
	// remove unchanged lanes while preserving dirty/ahead edits).
	for _, handle := range aborted {
		if skipDispose[handle.DelegateID] || handle.Isolation != "worktree" {
			continue
		}
		wt := h.session.disposeAbortedInlineWorktree(teardownCtx, handle.DelegateID)
		if wt != "" {
			handle.state.mu.Lock()
			handle.state.preservedWT = wt
			handle.state.mu.Unlock()
		}
	}
	slices.Sort(unawaitedID)
	return unawaitedID
}

func (h *sessionCodeAgentHost) reportTeardownStopError(handle *InlineDelegateHandle, err error) {
	if h == nil || h.session == nil || handle == nil || err == nil {
		return
	}
	h.session.emit(events.WarningData{
		Message: fmt.Sprintf("inline delegate %s teardown stop failed: %v", handle.DelegateID, err),
	})
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    handle.OuterCallID,
		InnerCallID:    handle.DelegateID,
		CellID:         handle.CellID,
		Kind:           "agent",
		Name:           handle.AgentType,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         "error",
		Error:          err.Error(),
		LaunchedHandle: handle.DelegateID,
	})
}

func (h *sessionCodeAgentHost) withdrawAndAbortHandle(handle *InlineDelegateHandle) {
	if handle == nil || handle.state == nil {
		return
	}
	st := handle.state
	st.releaseSlotOnce()

	st.mu.Lock()
	waiter := st.waiter
	waiting := st.waiting
	commits := slices.Clone(st.commits)
	st.commits = nil
	st.mu.Unlock()

	if waiter != nil && h.session.delegateController != nil {
		if h.session.delegateController.withdrawInlineWaiter(handle.DelegateID, handle.Generation, waiter) {
			// Resolve the withdrawn waiter through the fallback path without
			// draining it so any concurrent waitForDelegateInline unblocks
			// instead of hanging forever on <-waiter.resolution.
			select {
			case waiter.resolution <- delegateInlineResolution{fallback: true}:
			default:
			}
		} else if !waiting {
			// Delivery already claimed the waiter and no concurrent Wait is
			// draining it; abort any buffered delivery receipt before stop runs.
			select {
			case res := <-waiter.resolution:
				abortResolutionCommits(res)
			default:
			}
		}
	}
	if len(commits) > 0 {
		targetSet := make(map[*delegateToolResultCommit]bool, len(commits))
		for _, c := range commits {
			if c != nil {
				targetSet[c] = true
			}
		}
		h.session.abortQueuedDelegateDeliveryCommitsFor(handle.OuterCallID, targetSet)
	}
	if h.session.delegateController != nil {
		h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
	}
}

func (h *sessionCodeAgentHost) stopHandleGeneration(ctx context.Context, handle *InlineDelegateHandle) (stale bool, err error) {
	if handle == nil || h.session == nil || h.session.delegateController == nil {
		return false, nil
	}
	actor, err := h.session.delegateActor(ctx)
	if err != nil {
		return false, err
	}
	res, cancelPlan, plans, err := h.session.delegateController.StopSubtreeGeneration(ctx, actor, handle.DelegateID, handle.Generation)
	if errors.Is(err, errDelegateGenerationMismatch) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	h.session.delegateController.emitDelegateUpdates(plans)
	executeDelegateCancelPlan(cancelPlan)
	if res.done != nil {
		select {
		case <-res.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	if err := h.session.delegateController.waitFinalizationQuiesced(ctx, handle.DelegateID); err != nil {
		return false, err
	}
	if err := h.session.delegateController.waitStopDriverSettled(ctx); err != nil {
		return false, err
	}
	h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
	return false, nil
}

func abortResolutionCommits(res delegateInlineResolution) {
	for _, earlier := range res.earlier {
		if earlier.commit != nil {
			_, _ = earlier.commit.Complete(false)
		}
	}
	if res.commit != nil {
		_, _ = res.commit.Complete(false)
	}
}

func (h *sessionCodeAgentHost) buildBridgeAgentResult(handle *InlineDelegateHandle, packet delegatestore.TerminalPacket, childSess *Session) codemode.BridgeAgentResult {
	var parsed sendMessageResult
	populateDelegateSendResult(&parsed, packet)

	durMS := max(h.session.sclock().Now().Sub(handle.StartedAt).Milliseconds(), 0)
	var dataVal any
	if len(packet.StructuredResult) > 0 {
		var decoded any
		if json.Unmarshal(packet.StructuredResult, &decoded) == nil {
			dataVal = unwrapInlineStructuredData(decoded, packet.StructuredResultSource)
		}
	}
	structuredValid := parsed.StructuredResultValid
	if !handle.HasSchema && dataVal != nil && !parsed.StructuredResultValidSet {
		structuredValid = true
	}

	var usage llm.Usage
	if parsed.CumulativeUsage != nil {
		usage = usageFromCumulative(parsed.CumulativeUsage)
	} else if childSess != nil {
		usage = childSess.CumulativeUsageSnapshot()
	}

	worktreePath := ""
	mutated := childSess != nil && childSess.hasMutated.Load()
	if parsed.Worktree != nil && parsed.Worktree.Path != "" {
		worktreePath = parsed.Worktree.Path
		if parsed.Worktree.Dirty || parsed.Worktree.Ahead > 0 {
			mutated = true
		}
	} else if handle.Isolation == "worktree" && handle.WorktreePath != "" {
		if wt := h.session.inspectDelegateWorktree(handle.DelegateID); wt != nil {
			worktreePath = wt.Path
			if wt.Dirty || wt.Ahead > 0 {
				mutated = true
			}
		}
	}

	modelName := handle.Model
	if parsed.ResolvedModel != "" {
		modelName = parsed.ResolvedModel
	}
	agentType := handle.AgentType
	if parsed.AgentType != "" {
		agentType = parsed.AgentType
	}
	statusStr := string(parsed.Status)
	if statusStr == "" {
		statusStr = string(jobstore.StatusCompleted)
	}

	rec := &schema.CodeAgentCallRecord{
		DelegateID:     handle.DelegateID,
		ChildSessionID: handle.ChildSessionID,
		AgentType:      agentType,
		Model:          modelName,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         statusStr,
		TranscriptRef:  handle.TranscriptRef,
		Worktree:       worktreePath,
		DurationMS:     durMS,
		Mutated:        mutated,
	}

	return codemode.BridgeAgentResult{
		DelegateID:      handle.DelegateID,
		ChildSessionID:  handle.ChildSessionID,
		AgentType:       agentType,
		Model:           modelName,
		Status:          statusStr,
		Text:            parsed.Output,
		Data:            dataVal,
		StructuredValid: structuredValid,
		ArtifactsDir:    handle.ArtifactsDir,
		TranscriptRef:   handle.TranscriptRef,
		Worktree:        worktreePath,
		Usage:           usage,
		Warnings:        append([]string(nil), parsed.Warnings...),
		DurationMS:      durMS,
		Record:          rec,
	}
}

func usageFromCumulative(cu *schema.CumulativeUsage) llm.Usage {
	if cu == nil {
		return llm.Usage{}
	}
	u := llm.Usage{
		InputTokens:  int(cu.InputTokens),
		OutputTokens: int(cu.OutputTokens),
		TotalTokens:  int(cu.TotalTokens),
	}
	if cu.CacheReadTokens > 0 {
		v := int(cu.CacheReadTokens)
		u.CacheReadTokens = &v
	}
	return u
}

func unwrapInlineStructuredData(decoded any, source delegatestore.StructuredResultSource) any {
	if source != delegatestore.StructuredResultSourceDefaultEnvelope {
		return decoded
	}
	m, ok := decoded.(map[string]any)
	if !ok {
		return decoded
	}
	if inner, hasData := m["data"]; hasData {
		return inner
	}
	return decoded
}

func (s *Session) inspectDelegateWorktree(delegateID string) *delegateWorktreeReport {
	if s == nil || s.delegateController == nil {
		return nil
	}
	snap, err := s.delegateController.stableWorktreeSnapshotForOwner(s, delegateID)
	if err != nil {
		return nil
	}
	return s.descriptorWorktreeReport(snap.descriptor)
}

// releaseResidentInlineRuntime explicitly unhooks and closes an idle resident
// child *Session via ClaimIdleRuntimeRelease + teardownChildSession before any
// mid-session worktree lane disposal runs.
func (s *Session) releaseResidentInlineRuntime(ctx context.Context, delegateID string) {
	if s == nil || s.delegateController == nil || delegateID == "" {
		return
	}
	claim, _, err := s.delegateController.ClaimIdleRuntimeRelease(delegateID)
	if err != nil || claim == nil {
		return
	}
	s.delegateController.beginRuntimeReleaseInFlight(claim.entries)
	defer s.delegateController.endRuntimeReleaseInFlight(claim.entries)

	closed := make(map[string]*Session, len(claim.entries))
	for _, entry := range claim.entries {
		closed[entry.delegateID] = entry.runtime
		unhookReclaimedRuntimeRecord(entry)
	}
	if err := s.delegateController.CompleteRuntimeReclamation(claim, closed); err != nil {
		_ = s.delegateController.AbortRuntimeReclamation(claim)
		return
	}
	for _, entry := range claim.entries {
		teardownChildSession(ctx, entry.runtime)
	}
}

// disposeAbortedInlineWorktree safely disposes an aborted/stopped InlineOnly
// child's worktree lane mid-session:
//  1. Unhooks and closes the idle resident child *Session via
//     ClaimIdleRuntimeRelease + teardownChildSession.
//  2. Acquires the subtree lane handoff fence and evaluates laneAutoCollectible.
//  3. If dirty or ahead (not collectible), preserves the lane and returns its
//     path so the caller surfaces the preserved worktree info.
//  4. If unchanged/clean, closes resumability with allowControllerClose=false
//     and runs disposeUnchangedLaneMechanics (downgradeRelockKeep, force=false);
//     a late dirty write downgrades safely to kept and returns the path.
func (s *Session) disposeAbortedInlineWorktree(ctx context.Context, delegateID string) string {
	if s == nil || s.delegateController == nil || delegateID == "" {
		return ""
	}
	// Step 1: explicitly unhook and close the idle resident child *Session.
	s.releaseResidentInlineRuntime(ctx, delegateID)

	// Step 2: fence subtree lane handoff and inspect worktree state.
	if s.delegateController.beginSubtreeLaneHandoff(delegateID) != laneHandoffAcquired {
		return ""
	}
	defer s.delegateController.endSubtreeLaneHandoff(delegateID)

	state, err := s.delegateController.stableWorktreeSnapshotForOwner(s, delegateID)
	if err != nil {
		return ""
	}
	lanePath := filepath.Clean(strings.TrimSpace(state.descriptor.WorkingDir))
	if lanePath == "" || lanePath == "." || !laneWorktreePresent(lanePath) {
		return ""
	}
	metaDir := metaDirForLane(lanePath)
	sc, scErr := worktree.ReadSidecar(metaDir, delegateID)
	if scErr != nil {
		return lanePath
	}
	originalRoot := strings.TrimSpace(sc.OriginalRoot)
	if originalRoot == "" {
		return lanePath
	}
	controlEnv, envErr := s.delegateDisposeControlEnv(originalRoot)
	if envErr != nil {
		return lanePath
	}
	defer endEnvironmentScratch(controlEnv)

	run := s.newWorktreeGitRunner(ctx, controlEnv)
	locked, reason, lockErr := lockStateOf(run, lanePath)
	if lockErr != nil {
		return lanePath
	}
	st := worktree.Unlocked
	if locked {
		st = worktree.ClassifyReason(reason, s.id, delegateID)
	}
	if worktree.Decide(worktree.EvDisposeUnchanged, st) == worktree.ActRefuse {
		return lanePath
	}

	collectible, evalErr := laneAutoCollectible(run, lanePath, sc.BaseSHA, sc.MergeTarget)
	if evalErr != nil || !collectible {
		// Preserve dirty or ahead worktree and surface its path.
		return lanePath
	}

	// Unchanged/clean lane: close resumability (allowControllerClose = false)
	// before removing the worktree via disposeUnchangedLaneMechanics.
	_, _, plans, closeErr := s.delegateController.closeStableWorktreeResumability(s, delegateID, stableWorktreeDisposalReason, false)
	if closeErr != nil {
		return lanePath
	}
	s.delegateController.emitDelegateUpdates(plans)

	lane := isolationLane{
		delegateID: delegateID,
		path:       lanePath,
		branch:     sc.BranchOrName(),
	}
	outcome, _ := s.disposeUnchangedLaneMechanics(run, st, lane, metaDir, downgradeRelockKeep, false)
	if outcome != laneDisposed {
		// Late dirty write or declined lock: preserve and report path.
		if _, statErr := os.Stat(filepath.Join(lanePath, ".git")); statErr == nil {
			return lanePath
		}
	}
	return ""
}

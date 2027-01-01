package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const inlineTeardownTimeout = 30 * time.Second

// inlineStopOutcome reports how an inline handle's generation-fenced stop
// settled.
type inlineStopOutcome uint8

const (
	// inlineStopCompleted means this call's generation stop was admitted and
	// drained, so the handle's lane is this call's to dispose.
	inlineStopCompleted inlineStopOutcome = iota
	// inlineStopStale means the delegate advanced to a later generation, so
	// this teardown has nothing left to stop.
	inlineStopStale
	// inlineStopCoveredByAncestor means an ancestor subtree stop already owns
	// the target's cancellation; nothing here may wait on that stop or
	// dispose its lane.
	inlineStopCoveredByAncestor
)

// errCodeWorkerHeadroomExhausted is returned when a recursive child carrying
// run_code cannot reserve a descendant worker slot in the root code worker pool.
var errCodeWorkerHeadroomExhausted = errors.New("code worker pool headroom exhausted for recursive child delegate")

type ctxInlineDelegateSpecKey struct{}

type ctxInlineDelegateSendSpecKey struct{}

// inlineDelegateSendSpec carries one agents.send follow-up through the inner
// delegate_send dispatch: its wait ceiling, owning cell, the handle published
// on launch, and the raw result used to build the BridgeAgentResult cleanly.
type inlineDelegateSendSpec struct {
	waitMS      int
	cellID      string
	outerCallID string
	onCommitted func(desc delegatestore.Descriptor, generation uint64, waiter *delegateInlineWaiter, child *Session, releaseCodeSlot func())
	result      *sendMessageResult
}

type inlineDelegateCreateSpec struct {
	outerCallID string
	cellID      string
	tools       []string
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
	waitDone        chan struct{}
	waitErr         error
	result          codemode.BridgeAgentResult
	hasResult       bool
	commits         []*delegateToolResultCommit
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

func (s *Session) inlineToolPreflight(cellCtx, outerTurnCtx context.Context, toolName, fenceMsg string) (context.Context, context.Context, error) {
	if s == nil {
		return nil, nil, codemode.ErrAgentsUnavailable
	}
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if cellCtx == nil {
		cellCtx = outerTurnCtx
	}
	if s.isToolHookStopped() {
		return nil, nil, errors.New(fenceMsg)
	}
	if err := s.abortIfClosing(outerTurnCtx); err != nil {
		return nil, nil, err
	}
	if err := cellCtx.Err(); err != nil {
		return nil, nil, err
	}
	if s.reg == nil || s.reg.Get(toolName) == nil {
		return nil, nil, codemode.ErrAgentsUnavailable
	}
	return cellCtx, outerTurnCtx, nil
}

func (s *Session) dispatchInlineToolCall(dispatchCtx context.Context, call llm.ToolCallData) (res tool.ExecResult, hookStopped bool, hookStopReason string, err error) {
	prep := toolexec.PrepareResult{Call: call}
	if early, _ := s.runPreToolHooks(dispatchCtx, &call, prep); early != nil {
		if early.Err != nil {
			return tool.ExecResult{}, false, "", early.Err
		}
		return tool.ExecResult{}, false, "", errors.New(early.Output)
	}
	res = s.dispatchToolCall(dispatchCtx, call, false)
	earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, res)
	if earlyPost != nil {
		res = *earlyPost
	}
	if res.IsError {
		if res.Err != nil {
			return res, hookStopped, hookStopReason, res.Err
		}
		return res, hookStopped, hookStopReason, errors.New(res.Output)
	}
	return res, hookStopped, hookStopReason, nil
}

// runInlineDelegateWithOuterCtx authorizes and starts one InlineOnly
// cell-owned child delegate strictly through the authorized local ordinary
// branch of canonical delegate dispatch (PreToolUse/PostToolUse hooks,
// PreValidate, hub-only Manager refusal), validating opts.schema with
// CompileUntrustedJSONSchema, holding the shared codeEnvBarrier across
// environment selection, reserving descendant code worker headroom, and
// attaching RegisterInlineWaiter before CommitStart.
func (s *Session) runInlineDelegateWithOuterCtx(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, args inlineDelegateArgs) (InlineDelegateHandle, error) {
	cellCtx, outerTurnCtx, err := s.inlineToolPreflight(cellCtx, outerTurnCtx, "delegate", "inline delegate fenced after post-tool hook requested stop")
	if err != nil {
		return InlineDelegateHandle{}, err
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
	spec := &inlineDelegateCreateSpec{
		outerCallID: outerCallID,
		cellID:      cellID,
		tools:       slices.Clone(args.Tools),
	}
	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)
	dispatchCtx = context.WithValue(dispatchCtx, ctxInlineDelegateSpecKey{}, spec)

	_, hookStopped, hookStopReason, dispatchErr := s.dispatchInlineToolCall(dispatchCtx, call)
	if dispatchErr != nil {
		if hookStopped && args.OnHookStop != nil {
			args.OnHookStop(hookStopReason)
		}
		return InlineDelegateHandle{}, dispatchErr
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
type sessionCodeAgentHost struct {
	session *Session
	mu      sync.Mutex
	cells   map[string][]*InlineDelegateHandle
	byID    map[string]*InlineDelegateHandle
}

func newSessionCodeAgentHost(s *Session) *sessionCodeAgentHost {
	return &sessionCodeAgentHost{
		session: s,
		cells:   make(map[string][]*InlineDelegateHandle),
		byID:    make(map[string]*InlineDelegateHandle),
	}
}

// unknownInlineHandleError reports a handle id this host does not know. Inline
// handles live only for their spawning cell, so a lookup from another cell can
// never resolve one.
func unknownInlineHandleError(id string) error {
	return fmt.Errorf("unknown inline agent handle %q: inline handles live only for their spawning cell; await handle.wait() inside the same cell, use agents.run(), or resume a settled delegate with agents.send(id, msg)", id)
}

func inlineArgsFromBridge(req codemode.BridgeAgentRunRequest) inlineDelegateArgs {
	return inlineDelegateArgs{
		Prompt:              req.Prompt,
		AgentType:           req.AgentType,
		Model:               req.Model,
		ReasoningEffort:     req.ReasoningEffort,
		DelegationAllowance: req.DelegationAllowance,
		Schema:              req.Schema,
		Isolation:           req.Isolation,
		Tools:               req.Tools,
		Sandbox:             req.Sandbox,
		TimeoutMS:           req.TimeoutMS,
		Intent:              req.Intent,
		Phase:               req.Phase,
		OnHookStop:          req.OnHookStop,
	}
}

// Send resumes a settled inline delegate with a follow-up message. The resumed
// generation stays InlineOnly under the same cell, bounded by opts.timeout_ms
// (or the cell's own timeout), and answerable by a later wait()/stop().
func (h *sessionCodeAgentHost) Send(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error) {
	s := h.session
	cellCtx, outerTurnCtx, err := s.inlineToolPreflight(cellCtx, outerTurnCtx, "delegate_send", "inline delegate send fenced after post-tool hook requested stop")
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	target := strings.TrimSpace(req.DelegateID)
	message := strings.TrimSpace(req.Message)
	if target == "" || message == "" {
		return codemode.BridgeAgentResult{}, errors.New("invalid_request: delegate_id and message are required")
	}
	if err := s.admitToolExecution(outerTurnCtx); err != nil {
		return codemode.BridgeAgentResult{}, err
	}

	var prevAgentType string
	h.mu.Lock()
	if prev := h.byID[target]; prev != nil {
		prevAgentType = prev.AgentType
		if prev.state != nil {
			prev.state.mu.Lock()
			unawaited := !prev.state.settled && !prev.state.stopped && !prev.state.aborted
			prev.state.mu.Unlock()
			if unawaited {
				// Resuming over an unawaited spawn handle would leave this send
				// parked on its wait ceiling: the first generation's inline
				// delivery receipt is still undrained in that handle's waiter.
				h.mu.Unlock()
				return codemode.BridgeAgentResult{}, fmt.Errorf("invalid_request: inline agent handle %q has not been awaited yet; call await handle.wait() or handle.stop() before agents.send()", target)
			}
		}
	}
	h.mu.Unlock()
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

	waitMS := 0
	if req.TimeoutMS > 0 {
		waitMS = min(req.TimeoutMS, codemode.MaxTimeoutMS)
	}
	intent := strings.TrimSpace(req.Intent)
	if intent == "" {
		intent = appwire.Excerpt(message, appwire.MaxIntentRunes)
	}
	rawArgs, err := json.Marshal(map[string]any{
		"to":      target,
		"content": message,
		"intent":  intent,
	})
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

	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)
	var sendHandle *InlineDelegateHandle
	sendSpec := &inlineDelegateSendSpec{
		waitMS:      waitMS,
		cellID:      cellID,
		outerCallID: outerCallID,
		onCommitted: func(desc delegatestore.Descriptor, generation uint64, waiter *delegateInlineWaiter, child *Session, releaseCodeSlot func()) {
			childSessionID := desc.ChildSessionID
			if childSessionID == "" && child != nil {
				childSessionID = child.ID()
			}
			var artifactsDir string
			if dir, dirErr := delegatestore.ArtifactsDir(s.stateDir, childSessionID); dirErr == nil {
				artifactsDir = advertiseArtifactsDir(dir)
			}
			handle := &InlineDelegateHandle{
				DelegateID:     target,
				ChildSessionID: childSessionID,
				Generation:     generation,
				AgentType:      desc.AgentType,
				Model:          desc.ResolvedModel,
				TranscriptRef:  desc.TranscriptRef,
				ArtifactsDir:   artifactsDir,
				Isolation:      desc.Isolation,
				WorktreePath:   desc.WorkingDir,
				OuterCallID:    outerCallID,
				CellID:         cellID,
				Intent:         intent,
				Phase:          req.Phase,
				StartedAt:      s.sclock().Now(),
				HasSchema:      len(desc.ResultSchema) > 0,
				state: &inlineDelegateState{
					waiter:          waiter,
					releaseCodeSlot: releaseCodeSlot,
					childSession:    child,
				},
			}
			h.mu.Lock()
			h.byID[target] = handle
			replaced := false
			for i, existing := range h.cells[cellID] {
				if existing != nil && existing.DelegateID == target {
					h.cells[cellID][i] = handle
					replaced = true
					break
				}
			}
			if !replaced {
				h.cells[cellID] = append(h.cells[cellID], handle)
			}
			sendHandle = handle
			h.mu.Unlock()
		},
	}
	dispatchCtx = context.WithValue(dispatchCtx, ctxInlineDelegateSendSpecKey{}, sendSpec)

	act := &InlineDelegateHandle{
		DelegateID:  target,
		OuterCallID: outerCallID,
		CellID:      cellID,
		AgentType:   prevAgentType,
		Intent:      intent,
		Phase:       req.Phase,
	}
	startedAt := s.sclock().Now()
	h.emitAgentActivity(act, "started", 0, "")

	_, hookStopped, hookStopReason, dispatchErr := s.dispatchInlineToolCall(dispatchCtx, call)
	durMS := max(s.sclock().Now().Sub(startedAt).Milliseconds(), 0)
	if dispatchErr != nil {
		if sendHandle != nil && sendHandle.state != nil {
			// The resumed generation already settled and queued its delivery
			// commit under outerCallID even though the send result is an error
			// (failed status, or a PostToolUse hook rejected the result). Mark
			// the handle settled so TeardownCell leaves that commit for
			// appendToolResults instead of stalling on a stop.
			if sendSpec.result != nil && !sendSpec.result.TimedOut && !sendSpec.result.RunningInBackground {
				sendHandle.state.mu.Lock()
				sendHandle.state.settled = true
				sendHandle.state.mu.Unlock()
			}
			sendHandle.state.releaseSlotOnce()
		}
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		h.emitAgentActivity(act, "error", durMS, appwire.Excerpt(dispatchErr.Error(), appwire.MaxIntentRunes))
		return codemode.BridgeAgentResult{}, dispatchErr
	}
	if sendSpec.result == nil {
		return codemode.BridgeAgentResult{}, errors.New("inline delegate send did not return structured state")
	}
	parsed := *sendSpec.result

	// A wait that expired while the cell is still alive must stop the resumed
	// generation here so a JS try/catch cannot leave the child running in the
	// background. A canceled cell leaves sendHandle for TeardownCell to stop.
	if parsed.TimedOut {
		err := context.DeadlineExceeded
		if cellErr := cellCtx.Err(); cellErr != nil {
			err = cellErr
		} else {
			if _, stopErr := h.Stop(context.WithoutCancel(cellCtx), target); stopErr != nil {
				h.reportTeardownStopError(sendHandle, stopErr)
			}
		}
		h.emitAgentActivity(act, "error", durMS, err.Error())
		return codemode.BridgeAgentResult{}, err
	}

	var childSess *Session
	resultHandle := sendHandle
	if sendHandle != nil && sendHandle.state != nil {
		sendHandle.state.mu.Lock()
		sendHandle.state.settled = true
		childSess = sendHandle.state.childSession
		sendHandle.state.mu.Unlock()
		sendHandle.state.releaseSlotOnce()
	}
	if resultHandle == nil {
		resultHandle = act
	}

	out := h.buildBridgeAgentResultFromParsed(resultHandle, parsed, childSess, durMS)

	endStatus := "completed"
	endErr := ""
	if out.Status != string(jobstore.StatusCompleted) {
		endStatus = "error"
		endErr = appwire.Excerpt(out.Text, appwire.MaxIntentRunes)
	}
	act.DelegateID = out.DelegateID
	act.AgentType = out.Record.AgentType
	h.emitAgentActivity(act, endStatus, durMS, endErr)
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
	}
	return out, nil
}

func (h *sessionCodeAgentHost) emitAgentActivity(handle *InlineDelegateHandle, status string, durMS int64, errMsg string) {
	if h == nil || h.session == nil || handle == nil {
		return
	}
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    handle.OuterCallID,
		InnerCallID:    handle.DelegateID,
		CellID:         handle.CellID,
		Kind:           "agent",
		Name:           handle.AgentType,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         status,
		DurationMS:     durMS,
		Error:          errMsg,
		LaunchedHandle: handle.DelegateID,
	})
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

	h.emitAgentActivity(&stored, "started", 0, "")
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
		missingErr = unknownInlineHandleError(id)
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
	if existingDone := st.waitDone; existingDone != nil {
		// Another Wait call is already awaiting this handle's single delivery
		// channel; share its outcome instead of double-reading waiter.resolution.
		st.mu.Unlock()
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-existingDone:
			st.mu.Lock()
			res, hasRes, wErr := st.result, st.hasResult, st.waitErr
			st.mu.Unlock()
			if hasRes {
				return res, nil
			}
			if wErr != nil {
				return codemode.BridgeAgentResult{}, wErr
			}
			return codemode.BridgeAgentResult{}, context.Canceled
		case <-ctx.Done():
			return codemode.BridgeAgentResult{}, ctx.Err()
		}
	}
	waiter := st.waiter
	waitDone := make(chan struct{})
	st.waitDone = waitDone
	st.waitErr = nil
	st.waiting = true
	st.mu.Unlock()

	var retRes codemode.BridgeAgentResult
	var retErr error
	defer func() {
		st.mu.Lock()
		st.waiting = false
		if retErr != nil {
			st.waitErr = retErr
		}
		st.waitDone = nil
		st.mu.Unlock()
		close(waitDone)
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
			retErr = context.DeadlineExceeded
			return codemode.BridgeAgentResult{}, retErr
		}
		if ctx != nil && ctx.Err() != nil {
			retErr = ctx.Err()
			return codemode.BridgeAgentResult{}, retErr
		}
		retErr = context.Canceled
		return codemode.BridgeAgentResult{}, retErr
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
		retErr = context.Canceled
		return codemode.BridgeAgentResult{}, retErr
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
	retRes = res

	endStatus := "completed"
	endErr := ""
	if res.Status != string(jobstore.StatusCompleted) {
		endStatus = "error"
		endErr = appwire.Excerpt(res.Text, appwire.MaxIntentRunes)
	}
	h.emitAgentActivity(handle, endStatus, res.DurationMS, endErr)
	return retRes, nil
}

func (h *sessionCodeAgentHost) Stop(ctx context.Context, id string) (any, error) {
	id = strings.TrimSpace(id)
	h.mu.Lock()
	handle := h.byID[id]
	var missingErr error
	if handle == nil || handle.state == nil {
		missingErr = unknownInlineHandleError(id)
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
	outcome, stopErr := h.stopHandleGeneration(teardownCtx, handle)
	if stopErr != nil {
		return nil, stopErr
	}
	worktreeInfo := ""
	if outcome == inlineStopCompleted && handle.Isolation == "worktree" {
		// The lane's disposal takes the cleanup budget, not the stop's deadline.
		disposeCtx, cancelDispose := ensureCloseBudget(context.WithoutCancel(ctx))
		worktreeInfo = h.session.disposeAbortedInlineWorktree(disposeCtx, handle.DelegateID, handle.WorktreePath)
		cancelDispose()
	}
	out := map[string]any{
		"delegate_id": handle.DelegateID,
		"status":      "stopped",
	}
	if outcome == inlineStopStale {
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
func (h *sessionCodeAgentHost) TeardownCell(ctx context.Context, cellID string) []string {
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
			continue
		}
		aborted = append(aborted, handle)
		if !wasExplicitlyStopped {
			unawaitedID = append(unawaitedID, handle.DelegateID)
		}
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
		outcome, err := h.stopHandleGeneration(teardownCtx, handle)
		if err != nil {
			skipDispose[handle.DelegateID] = true
			h.reportTeardownStopError(handle, err)
			continue
		}
		if outcome != inlineStopCompleted {
			skipDispose[handle.DelegateID] = true
		}
	}

	// Phase 3: safe mid-session worktree disposal for aborted non-stale
	// worktree children (unhook & close resident *Session first, then safely
	// remove unchanged lanes while preserving dirty/ahead edits). The lanes
	// share one cleanup budget. The teardown deadline bounds the stops, not
	// these disposals.
	disposeCtx, cancelDispose := ensureCloseBudget(baseCtx)
	defer cancelDispose()
	for _, handle := range aborted {
		if skipDispose[handle.DelegateID] || handle.Isolation != "worktree" {
			continue
		}
		_ = h.session.disposeAbortedInlineWorktree(disposeCtx, handle.DelegateID, handle.WorktreePath)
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
	h.emitAgentActivity(handle, "error", 0, err.Error())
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
			resolveDelegateInlineClaim(waiter, delegateInlineResolution{fallback: true})
		} else if !waiting {
			// Delivery already claimed the waiter and no concurrent Wait is
			// draining it. Seal the single resolution slot with a fallback
			// before draining it: a publication already in flight completes
			// and is aborted here, while a later publication loses the
			// resolveOnce and aborts its own receipt.
			fallback := delegateInlineResolution{fallback: true}
			resolveDelegateInlineClaim(waiter, fallback)
			select {
			case res := <-waiter.resolution:
				abortResolutionCommits(res)
				// An agents.send wait does not register on the handle, so
				// leave the fallback signal for one that starts after teardown.
				// The drain freed the single slot and resolveOnce is spent, so
				// no other producer can refill it before this send.
				waiter.resolution <- fallback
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

func (h *sessionCodeAgentHost) stopHandleGeneration(ctx context.Context, handle *InlineDelegateHandle) (inlineStopOutcome, error) {
	if handle == nil || h.session == nil || h.session.delegateController == nil {
		return inlineStopCompleted, nil
	}
	actor, err := h.session.delegateActor(ctx)
	if err != nil {
		return inlineStopCompleted, err
	}
	res, cancelPlan, plans, err := h.session.delegateController.StopSubtreeGeneration(ctx, actor, handle.DelegateID, handle.Generation)
	if errors.Is(err, errDelegateGenerationMismatch) {
		return inlineStopStale, nil
	}
	if errors.Is(err, errDelegateStopCoveredByAncestor) {
		// The ancestor's stop already owns this target's cancellation. Waiting
		// on its done channel from inside the subtree the ancestor is stopped
		// with would wait for this very teardown to finish, so return at once.
		return inlineStopCoveredByAncestor, nil
	}
	if err != nil {
		return inlineStopCompleted, err
	}
	h.session.delegateController.emitDelegateUpdates(plans)
	executeDelegateCancelPlan(cancelPlan)
	h.session.stopSubtreeDrives(handle.DelegateID)
	h.session.endSubtreeOwnTimers(handle.DelegateID)
	if res.done != nil {
		select {
		case <-res.done:
		case <-ctx.Done():
			return inlineStopCompleted, ctx.Err()
		}
	}
	if err := h.session.delegateController.waitFinalizationQuiesced(ctx, handle.DelegateID); err != nil {
		return inlineStopCompleted, err
	}
	if err := h.session.delegateController.waitStopDriverSettled(ctx); err != nil {
		return inlineStopCompleted, err
	}
	h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
	return inlineStopCompleted, nil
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
	return h.buildBridgeAgentResultFromParsed(handle, parsed, childSess, durMS)
}

func (h *sessionCodeAgentHost) buildBridgeAgentResultFromParsed(handle *InlineDelegateHandle, parsed sendMessageResult, childSess *Session, durMS int64) codemode.BridgeAgentResult {
	var dataVal any
	switch raw := parsed.StructuredResult.(type) {
	case json.RawMessage:
		if len(raw) > 0 {
			var decoded any
			if json.Unmarshal(raw, &decoded) == nil {
				dataVal = unwrapInlineStructuredData(decoded, parsed.StructuredResultSource)
			}
		}
	case nil:
	default:
		dataVal = unwrapInlineStructuredData(raw, parsed.StructuredResultSource)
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

	delegateID := handle.DelegateID
	if delegateID == "" {
		delegateID = parsed.DelegateID
	}
	transcriptRef := handle.TranscriptRef
	if parsed.TranscriptRef != "" {
		transcriptRef = parsed.TranscriptRef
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
		DelegateID:     delegateID,
		ChildSessionID: handle.ChildSessionID,
		AgentType:      agentType,
		Model:          modelName,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         statusStr,
		TranscriptRef:  transcriptRef,
		Worktree:       worktreePath,
		DurationMS:     durMS,
		Mutated:        mutated,
	}

	return codemode.BridgeAgentResult{
		DelegateID:      delegateID,
		Status:          statusStr,
		Text:            parsed.Output,
		Data:            dataVal,
		StructuredValid: structuredValid,
		ArtifactsDir:    handle.ArtifactsDir,
		TranscriptRef:   transcriptRef,
		Worktree:        worktreePath,
		Usage:           usage,
		Warnings:        slices.Clone(parsed.Warnings),
		DurationMS:      durMS,
		Record:          rec,
	}
}

func usageFromCumulative(cu *schema.CumulativeUsage) llm.Usage {
	if cu == nil {
		return llm.Usage{}
	}
	return llm.Usage{
		InputTokens:     int(cu.InputTokens),
		OutputTokens:    int(cu.OutputTokens),
		TotalTokens:     int(cu.TotalTokens),
		CacheReadTokens: cacheReadPtr(cu.CacheReadTokens),
	}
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
	return s.descriptorWorktreeReport(snap.descriptor, false)
}

// disposeAbortedInlineWorktree retires an aborted/stopped InlineOnly child's
// worktree lane mid-session through the canonical dispose ladder. It returns
// the lane path when the lane survives (dirty, ahead, or a late write
// downgraded the removal to kept) so the caller can surface it.
func (s *Session) disposeAbortedInlineWorktree(ctx context.Context, delegateID, fallbackPath string) string {
	if s == nil || delegateID == "" {
		return ""
	}
	res, err := s.worktreeDispose(ctx, delegateID, worktree.DisposeOptions{})
	if res.Warning != "" {
		s.emit(events.WarningData{Message: res.Warning})
	}
	if err == nil && !worktree.CheckoutPresent(res.LanePath) {
		return ""
	}
	path := res.LanePath
	if path == "" {
		path = fallbackPath
	}
	if path != "" && worktree.CheckoutPresent(path) {
		return path
	}
	return ""
}

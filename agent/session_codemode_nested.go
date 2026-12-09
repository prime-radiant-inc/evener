package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Typed error codes surfaced on nestedToolOutcome.ErrorCode and
// schema.CodeToolCallRecord.ErrorCode.
const (
	codeErrRejected      = "rejected"
	codeErrValidation    = "validation"
	codeErrBreakerParked = "breaker_parked"
	codeErrSandboxDenied = "sandbox_denied"
	codeErrHookStopped   = "hook_stopped"
	codeErrCanceled      = "canceled"
	codeErrToolError     = "tool_error"
)

const codeSettledJobsFooterPrefix = "\n[code_settled_jobs] "

// nestedCallScheduler enforces arrival-ordered FIFO read/write barriers across
// concurrent nested tool calls within one code cell (and doubles as the
// session's environment-switch RW barrier for manage_worktree vs agents.*):
// consecutive readOnly admissions execute concurrently; any non-readOnly
// admission waits for all earlier admitted calls to settle, runs exclusively,
// and blocks later admissions until it completes.
type nestedCallScheduler struct {
	mu          sync.Mutex
	activeReads int
	activeWrite bool
	queue       []*nestedCallWaiter
}

type nestedCallWaiter struct {
	readOnly bool
	ready    chan struct{}
}

// nestedCallTicket holds a pre-enqueued FIFO slot in a nestedCallScheduler so
// frame arrival order is captured synchronously before spawning tool goroutines.
type nestedCallTicket struct {
	sched       *nestedCallScheduler
	readOnly    bool
	waiter      *nestedCallWaiter
	releaseOnce sync.Once
}

// Enqueue reserves a read (shared) or write (exclusive) position in strict FIFO
// arrival order without blocking. Callers must always pair Enqueue with Release
// (directly or via defer) even if Await is never reached.
func (s *nestedCallScheduler) Enqueue(readOnly bool) *nestedCallTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 && !s.activeWrite && (readOnly || s.activeReads == 0) {
		if readOnly {
			s.activeReads++
		} else {
			s.activeWrite = true
		}
		return &nestedCallTicket{sched: s, readOnly: readOnly}
	}
	waiter := &nestedCallWaiter{
		readOnly: readOnly,
		ready:    make(chan struct{}),
	}
	s.queue = append(s.queue, waiter)
	return &nestedCallTicket{sched: s, readOnly: readOnly, waiter: waiter}
}

// Await blocks until the enqueued slot is granted or ctx cancels. On error it
// releases the ticket automatically.
func (t *nestedCallTicket) Await(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if t.waiter == nil {
		if err := ctx.Err(); err != nil {
			t.Release()
			return err
		}
		return nil
	}
	select {
	case <-t.waiter.ready:
		if err := ctx.Err(); err != nil {
			t.Release()
			return err
		}
		return nil
	case <-ctx.Done():
		t.Release()
		return ctx.Err()
	}
}

// Release frees the ticket's queue position or active slot and wakes eligible
// waiters. Idempotent.
func (t *nestedCallTicket) Release() {
	if t == nil || t.sched == nil {
		return
	}
	t.releaseOnce.Do(func() {
		s := t.sched
		s.mu.Lock()
		if t.waiter != nil {
			if idx := slices.Index(s.queue, t.waiter); idx >= 0 {
				s.queue = slices.Delete(s.queue, idx, idx+1)
				s.dispatchLocked()
				s.mu.Unlock()
				return
			}
		}
		if t.readOnly {
			s.activeReads--
		} else {
			s.activeWrite = false
		}
		s.dispatchLocked()
		s.mu.Unlock()
	})
}

// Admit acquires a read (shared) or write (exclusive) slot in strict FIFO
// arrival order. It returns an idempotent release function on success, or ctx's
// error if ctx cancels before the slot is granted.
func (s *nestedCallScheduler) Admit(ctx context.Context, readOnly bool) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := s.Enqueue(readOnly)
	if err := t.Await(ctx); err != nil {
		return nil, err
	}
	return t.Release, nil
}

func (s *nestedCallScheduler) dispatchLocked() {
	for len(s.queue) > 0 {
		head := s.queue[0]
		if head.readOnly {
			if s.activeWrite {
				return
			}
			s.queue = s.queue[1:]
			s.activeReads++
			close(head.ready)
		} else {
			if s.activeWrite || s.activeReads > 0 {
				return
			}
			s.queue = s.queue[1:]
			s.activeWrite = true
			close(head.ready)
			return
		}
	}
}

// NestedToolRequest describes one nested tools.* invocation originating from a
// run_code cell.
type NestedToolRequest struct {
	CallID        string
	Tool          string
	Args          json.RawMessage
	Phase         string
	Scheduler     *nestedCallScheduler
	Ticket        *nestedCallTicket
	EscalationMu  *sync.Mutex
	ExtendTimeout func(minRemaining time.Duration)
	OnHookStop    func(reason string)
}

// NestedSettledJob records a terminal job observation made by a nested tool
// call (job_status or an oversized foreground shell).
type NestedSettledJob struct {
	JobID  string `json:"job_id"`
	Status string `json:"status"`
}

// NestedMedia captures binary image or PDF data returned by a nested tool call
// (such as read_file) for single-attachment forwarding onto the outer run_code
// result.
type NestedMedia struct {
	Data       []byte
	MediaType  string
	Prompt     string
	SourcePath string
}

// nestedToolOutcome holds the structured result, audit record, and side-channel
// observations produced by one Session.execNestedTool call.
type nestedToolOutcome struct {
	Result          tool.ExecResult
	Record          schema.CodeToolCallRecord
	OK              bool
	ErrorCode       string
	ErrorMessage    string
	StructuredValue any
	BreakerHint     string
	ArtifactRef     string
	SettledJob      *NestedSettledJob
	LaunchedHandle  string
	Media           *NestedMedia
	HookStopped     bool
	HookStopReason  string
}

// isCodeForbiddenTool reports whether a canonical tool name must never execute
// inside a run_code cell.
func isCodeForbiddenTool(canonical, resultToolName string, regTool *tool.RegisteredTool) bool {
	if regTool != nil && regTool.CodeForbidden {
		return true
	}
	switch canonical {
	case "run_code", "communicate", "ask_user", "update_goal", "use_skill", "compact_context":
		return true
	}
	return resultToolName != "" && canonical == resultToolName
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

// emitCodeCallActivity emits a live nested code-cell activity event and, when
// an activity starts with a non-empty intent, forwards that intent line to the
// session's live LatestIntent channel.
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

// notifyNestedToolWatch feeds a completed nested run_code tool call directly
// into the session's watch matcher as an assistant.tool event without emitting
// a top-level EventToolCallEnd onto the session stream or creating transcript
// rows. Preserves watch event_filter (canonical tool_name, ok/error status),
// every-Nth throttling, target matching, causal provenance rules, and the same
// watch-frame argument/output bounding as direct tool calls.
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

type ctxNestedShellTimeoutMSKey struct{}

func withNestedShellTimeoutMS(ctx context.Context, ms int) context.Context {
	return context.WithValue(ctx, ctxNestedShellTimeoutMSKey{}, ms)
}

func nestedShellTimeoutMSFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	ms, ok := ctx.Value(ctxNestedShellTimeoutMSKey{}).(int)
	return ms, ok && ms > 0
}

// prepareNestedShellArgsForHooks validates an optional nested timeout_ms
// argument on tools.shell and translates it to max_runtime_ms in the JSON
// arguments handed to PreToolUse hooks so hooks can observe and cap the
// effective command runtime.
func prepareNestedShellArgsForHooks(argsMap map[string]any, rawArgs json.RawMessage) (map[string]any, json.RawMessage, error) {
	if argsMap == nil {
		return nil, rawArgs, nil
	}
	rawVal, exists := argsMap["timeout_ms"]
	if !exists || rawVal == nil {
		return argsMap, rawArgs, nil
	}
	f, ok := rawVal.(float64)
	if !ok || f < 1 || f > float64(codemode.MaxTimeoutMS) || f != float64(int(f)) {
		return nil, rawArgs, fmt.Errorf("timeout_ms must be an integer between 1 and %d", codemode.MaxTimeoutMS)
	}
	if mode, _ := argsMap["mode"].(string); shellMode(mode) == shellModeDetached {
		return nil, rawArgs, errDetachedShellTimeout
	}
	cleaned := maps.Clone(argsMap)
	delete(cleaned, "timeout_ms")
	// Preserve an existing tighter max_runtime_ms if both were supplied.
	effective := int(f)
	if existing, ok := cleaned["max_runtime_ms"]; ok && existing != nil {
		ef, ok := existing.(float64)
		if !ok || ef < 0 || ef > float64(codemode.MaxTimeoutMS) || ef != float64(int(ef)) {
			return nil, rawArgs, fmt.Errorf("max_runtime_ms must be an integer between 0 and %d", codemode.MaxTimeoutMS)
		}
		if ef > 0 && int(ef) < effective {
			effective = int(ef)
		}
	}
	cleaned["max_runtime_ms"] = float64(effective)
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return nil, rawArgs, err
	}
	return cleaned, encoded, nil
}

// finalizeNestedShellRuntime validates the post-hook runtime fields
// (max_runtime_ms and/or timeout_ms), rejects mode="detached" with a positive
// deadline, and returns both the effective runtime and a schema-clean JSON copy
// with runtime-only keys stripped so DefShell's strict schema stays intact.
func finalizeNestedShellRuntime(rawArgs json.RawMessage) (effectiveMS int, dispatchArgs json.RawMessage, err error) {
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		return 0, rawArgs, nil
	}
	var argsMap map[string]any
	_ = json.Unmarshal(rawArgs, &argsMap)
	if argsMap == nil {
		return 0, rawArgs, nil
	}
	parseOptMS := func(key string) (int, bool, error) {
		v, exists := argsMap[key]
		if !exists || v == nil {
			return 0, false, nil
		}
		f, ok := v.(float64)
		if !ok || f < 0 || f > float64(codemode.MaxTimeoutMS) || f != float64(int(f)) {
			return 0, false, fmt.Errorf("%s must be an integer between 0 and %d", key, codemode.MaxTimeoutMS)
		}
		return int(f), true, nil
	}
	maxMS, hasMax, err := parseOptMS("max_runtime_ms")
	if err != nil {
		return 0, rawArgs, err
	}
	timeoutMS, hasTimeout, err := parseOptMS("timeout_ms")
	if err != nil {
		return 0, rawArgs, err
	}
	if !hasMax && !hasTimeout {
		return 0, rawArgs, nil
	}
	switch {
	case hasMax && hasTimeout:
		switch {
		case maxMS == 0:
			effectiveMS = timeoutMS
		case timeoutMS == 0:
			effectiveMS = maxMS
		default:
			effectiveMS = min(maxMS, timeoutMS)
		}
	case hasTimeout:
		effectiveMS = timeoutMS
	default:
		effectiveMS = maxMS
	}
	if effectiveMS > 0 {
		if mode, _ := argsMap["mode"].(string); shellMode(mode) == shellModeDetached {
			return 0, rawArgs, errDetachedShellTimeout
		}
	}
	stripped := maps.Clone(argsMap)
	delete(stripped, "max_runtime_ms")
	delete(stripped, "timeout_ms")
	encoded, err := json.Marshal(stripped)
	if err != nil {
		return 0, rawArgs, err
	}
	return effectiveMS, encoded, nil
}

// execNestedTool dispatches one nested host tool call on behalf of a run_code
// cell while preserving arrival-ordered read/write barriers, PreToolUse and
// PostToolUse/PostToolUseFailure hook parity, dual call IDs for delegate_send,
// serialized sandbox escalation paused against cell timers, conservative
// terminal job extraction, media capture, and live nested activity reporting.
func (s *Session) execNestedTool(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, pauseTimer func(bool), req NestedToolRequest) nestedToolOutcome {
	if req.Ticket != nil {
		defer req.Ticket.Release()
	}
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if cellCtx == nil {
		cellCtx = outerTurnCtx
	}
	innerCallID := strings.TrimSpace(req.CallID)
	if innerCallID == "" {
		innerCallID = "code-" + ulid.Make().String()
	}

	canonical := s.canonicalToolName(req.Tool)
	rawArgs := req.Args
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage("{}")
	}
	rawErr := tool.ValidateRawArguments(rawArgs)

	var argsMap map[string]any
	if rawErr == nil {
		_ = json.Unmarshal(rawArgs, &argsMap)
	}
	intent := resolveNestedToolIntent(canonical, argsMap)
	argsPreview := nestedToolArgsPreview(rawArgs)

	failOutcome := func(code, msg string, res tool.ExecResult) nestedToolOutcome {
		if res.CallID == "" {
			res.CallID = innerCallID
		}
		if res.ToolName == "" {
			res.ToolName = canonical
		}
		if res.Output == "" {
			res.Output = msg
		}
		if res.FullOutput == "" {
			res.FullOutput = msg
		}
		res.IsError = true
		return nestedToolOutcome{
			Result:       res,
			OK:           false,
			ErrorCode:    code,
			ErrorMessage: msg,
			Record: schema.CodeToolCallRecord{
				CallID:      innerCallID,
				Tool:        canonical,
				Intent:      intent,
				Phase:       req.Phase,
				ArgsPreview: argsPreview,
				OK:          false,
				DurationMS:  res.DurationMS,
				ErrorCode:   code,
			},
		}
	}

	if s.isToolHookStopped() {
		return failOutcome(codeErrHookStopped, "tool call fenced after post-tool hook requested stop", tool.ExecResult{})
	}
	if err := s.abortIfClosing(outerTurnCtx); err != nil {
		return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
	}
	if err := cellCtx.Err(); err != nil {
		return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
	}

	registered := s.reg.Get(canonical)
	if isCodeForbiddenTool(canonical, s.resultToolName(), registered) {
		return failOutcome(codeErrRejected, fmt.Sprintf("tool %q is not callable from run_code", canonical), tool.ExecResult{Rejected: true})
	}
	if registered == nil {
		return failOutcome(codeErrRejected, fmt.Sprintf("unknown tool %q", canonical), tool.ExecResult{Rejected: true})
	}

	if canonical == "shell" && rawErr == nil && argsMap != nil {
		var tErr error
		argsMap, rawArgs, tErr = prepareNestedShellArgsForHooks(argsMap, rawArgs)
		if tErr != nil {
			return failOutcome(codeErrValidation, tErr.Error(), tool.ExecResult{Err: tErr})
		}
	}

	// Arrival-ordered FIFO scheduling across nested calls within the cell.
	if req.Ticket != nil {
		if err := req.Ticket.Await(cellCtx); err != nil {
			return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
		}
	} else if req.Scheduler != nil {
		releaseSched, err := req.Scheduler.Admit(cellCtx, registered.ReadOnly)
		if err != nil {
			return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
		}
		defer releaseSched()
	}

	// Re-check fences after waiting in the scheduler.
	if s.isToolHookStopped() {
		return failOutcome(codeErrHookStopped, "tool call fenced after post-tool hook requested stop", tool.ExecResult{})
	}
	if err := cellCtx.Err(); err != nil {
		return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
	}
	if err := s.admitToolExecution(outerTurnCtx); err != nil {
		return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
	}

	call := llm.ToolCallData{
		ID:        innerCallID,
		Name:      canonical,
		Type:      "function",
		Arguments: rawArgs,
	}
	prep := prepareResult{
		Call:                 call,
		RawArgumentsRejected: rawErr != nil,
	}

	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)

	if early, changed := s.runPreToolHooks(dispatchCtx, &call, prep); early != nil {
		return failOutcome(codeErrRejected, early.Output, *early)
	} else if changed {
		if tool.ValidateRawArguments(call.Arguments) == nil {
			var updatedArgs map[string]any
			if json.Unmarshal(call.Arguments, &updatedArgs) == nil {
				argsMap = updatedArgs
				intent = resolveNestedToolIntent(canonical, argsMap)
			}
		}
		argsPreview = nestedToolArgsPreview(call.Arguments)
	}

	if s.isToolHookStopped() {
		return failOutcome(codeErrHookStopped, "tool call fenced after post-tool hook requested stop", tool.ExecResult{})
	}
	if err := s.abortIfClosing(outerTurnCtx); err != nil {
		return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
	}
	if err := cellCtx.Err(); err != nil {
		return failOutcome(codeErrCanceled, err.Error(), tool.ExecResult{Err: err})
	}

	dispatchCall := call
	var effectiveShellTimeoutMS int
	if canonical == "shell" {
		var tErr error
		effectiveShellTimeoutMS, dispatchCall.Arguments, tErr = finalizeNestedShellRuntime(call.Arguments)
		if tErr != nil {
			return failOutcome(codeErrValidation, tErr.Error(), tool.ExecResult{Err: tErr})
		}
		if effectiveShellTimeoutMS > 0 {
			dispatchCtx = withNestedShellTimeoutMS(dispatchCtx, effectiveShellTimeoutMS)
		}
	}

	// Extend the default cell timeout right before dispatching an admitted
	// shell command (after FIFO scheduler wait and PreToolUse hooks) using the
	// validated post-hook runtime so queued commands do not starve later serial
	// shells while hook caps take full effect.
	if effectiveShellTimeoutMS > 0 && req.ExtendTimeout != nil {
		req.ExtendTimeout(time.Duration(effectiveShellTimeoutMS)*time.Millisecond + 10*time.Second)
	}

	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: outerCallID,
		InnerCallID: innerCallID,
		CellID:      cellID,
		Kind:        "tool",
		Name:        canonical,
		Intent:      intent,
		Phase:       req.Phase,
		Status:      "started",
	})

	res := s.dispatchToolCall(dispatchCtx, dispatchCall, false)

	// Serialize sandbox escalations to at most 1 pending card per cell, pause the
	// cell wall-clock timer while awaiting the human so human latency never trips
	// the cell timeout, and wait on dispatchCtx (derived from cellCtx) so cell
	// cancellation or sibling failure unblocks the waiter and clears the card.
	if denied, ok := sandbox.AsDenied(res.Err); ok && s.escalationAllowed(call.Name, denied) {
		escMu := req.EscalationMu
		if escMu == nil {
			escMu = &s.codeEscalationMu
		}
		res = s.escalateNestedSandboxDenial(dispatchCtx, escMu, pauseTimer, outerCallID, call, res)
	}

	var artifactRef string
	if !hasJobTranscriptRef(res.StructuredValue) {
		artifactRef = s.retainToolArtifact(&res)
		if artifactRef == "" && structuredValueTruncated(res.StructuredValue) && len(res.RecoverableOutput) > 0 {
			if ref, err := s.putArtifact(res.RecoverableOutput); err == nil {
				artifactRef = ref
			}
		}
	}
	settledJob := extractNestedSettledJob(canonical, res)
	launchedHandle := extractNestedLaunchedHandle(canonical, argsMap, res)
	media := extractNestedMedia(argsMap, res)

	earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, res)
	if earlyPost != nil {
		res = *earlyPost
	}
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
	}

	endStatus := "completed"
	endErr := ""
	errCode := ""
	if res.IsError {
		endStatus = "error"
		endErr = appwire.Excerpt(res.Output, appwire.MaxIntentRunes)
		errCode = classifyNestedToolErrorCode(res)
	}

	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID:    outerCallID,
		InnerCallID:    innerCallID,
		CellID:         cellID,
		Kind:           "tool",
		Name:           canonical,
		Intent:         intent,
		Phase:          req.Phase,
		Status:         endStatus,
		DurationMS:     res.DurationMS,
		Error:          endErr,
		LaunchedHandle: launchedHandle,
	})
	watchOut := res.FullOutput
	if watchOut == "" {
		watchOut = res.Output
	}
	watchErr := ""
	if res.IsError {
		watchErr = watchOut
		watchOut = ""
	}
	s.notifyNestedToolWatch(canonical, innerCallID, call.Arguments, watchOut, watchErr, res.ToolState)

	return nestedToolOutcome{
		Result:          res,
		OK:              !res.IsError,
		ErrorCode:       errCode,
		ErrorMessage:    nestedErrorMessage(res),
		StructuredValue: res.StructuredValue,
		BreakerHint:     res.BreakerHint,
		ArtifactRef:     artifactRef,
		SettledJob:      settledJob,
		LaunchedHandle:  launchedHandle,
		Media:           media,
		HookStopped:     hookStopped,
		HookStopReason:  hookStopReason,
		Record: schema.CodeToolCallRecord{
			CallID:         innerCallID,
			Tool:           canonical,
			Intent:         intent,
			Phase:          req.Phase,
			ArgsPreview:    argsPreview,
			OK:             !res.IsError,
			DurationMS:     res.DurationMS,
			ErrorCode:      errCode,
			LaunchedHandle: launchedHandle,
		},
	}
}

func nestedDispatchContext(cellCtx, outerTurnCtx context.Context, outerCallID, innerCallID string) context.Context {
	ctx := context.WithValue(cellCtx, ctxToolCallID, innerCallID)
	if outerCallID != "" {
		ctx = context.WithValue(ctx, ctxOuterToolCallID, outerCallID)
	}
	if ctx.Value(delegateRunLeaseContextKey{}) == nil {
		if lease, ok := outerTurnCtx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok {
			ctx = context.WithValue(ctx, delegateRunLeaseContextKey{}, lease)
		}
	}
	return ctx
}

func (s *Session) escalateNestedSandboxDenial(dispatchCtx context.Context, escMu *sync.Mutex, pauseTimer func(bool), outerCallID string, call llm.ToolCallData, res tool.ExecResult) tool.ExecResult {
	escMu.Lock()
	defer escMu.Unlock()
	if dispatchCtx.Err() != nil || s.isClosingOrClosed() {
		return res
	}
	if pauseTimer != nil {
		pauseTimer(true)
		defer pauseTimer(false)
	}
	return s.escalateOnSandboxDenialWithIDs(dispatchCtx, call.Name, outerCallID, call.ID, res, toolCallRerunner{session: s, call: call}.run)
}

func classifyNestedToolErrorCode(res tool.ExecResult) string {
	if _, ok := sandbox.AsDenied(res.Err); ok {
		return codeErrSandboxDenied
	}
	if res.PrevalOnly || res.ValidationRejected {
		return codeErrValidation
	}
	if res.Rejected {
		if res.BreakerParked || res.BreakerHint != "" {
			return codeErrBreakerParked
		}
		return codeErrRejected
	}
	if errors.Is(res.Err, context.Canceled) || errors.Is(res.Err, context.DeadlineExceeded) {
		return codeErrCanceled
	}
	return codeErrToolError
}

func nestedErrorMessage(res tool.ExecResult) string {
	if !res.IsError {
		return ""
	}
	return res.Output
}

func structuredValueTruncated(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	trunc, _ := m["truncated"].(bool)
	return trunc
}

func hasJobTranscriptRef(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	if ref, _ := m["transcript_ref"].(string); strings.HasPrefix(ref, "job:") {
		return true
	}
	if jobID, _ := m["job_id"].(string); jobID != "" {
		return true
	}
	return false
}

func resolveNestedToolIntent(canonical string, args map[string]any) string {
	if d := strings.TrimSpace(toolStartDescription(args)); d != "" {
		return d
	}
	for _, key := range []string{"file_path", "path", "pattern", "command", "to", "target", "operation", "url", "query", "prompt"} {
		if v, ok := args[key].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return appwire.Excerpt(canonical+" "+trimmed, appwire.MaxIntentRunes)
			}
		}
	}
	return canonical
}

func nestedToolArgsPreview(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	return runetrim.Cut(trimmed, schema.MaxCodeCallArgsPreviewBytes)
}

func extractNestedSettledJob(canonical string, result tool.ExecResult) *NestedSettledJob {
	if result.IsError || (canonical != "job_status" && canonical != "shell") {
		return nil
	}
	var reply struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Mode   string `json:"mode"`
	}
	if err := json.Unmarshal(result.ToolState, &reply); err != nil || reply.JobID == "" || !jobstore.Status(reply.Status).IsTerminal() {
		return nil
	}
	if canonical == "shell" && reply.Mode != string(shellModeForeground) {
		return nil
	}
	return &NestedSettledJob{JobID: reply.JobID, Status: reply.Status}
}

func extractNestedLaunchedHandle(canonical string, args map[string]any, result tool.ExecResult) string {
	if result.IsError {
		return ""
	}
	var payload struct {
		JobID      string `json:"job_id"`
		DelegateID string `json:"delegate_id"`
		WatchID    string `json:"watch_id"`
		Mode       string `json:"mode"`
		Status     string `json:"status"`
		TimedOut   bool   `json:"timed_out"`
	}
	raw := result.ToolState
	if len(raw) == 0 && len(result.Output) > 0 {
		raw = []byte(result.Output)
	}
	if len(raw) == 0 || json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	switch canonical {
	case "shell":
		// Completed foreground shells settled in-band and are not live background handles.
		if payload.Mode == string(shellModeForeground) && !payload.TimedOut && jobstore.Status(payload.Status).IsTerminal() {
			return ""
		}
		return payload.JobID
	case "delegate":
		return payload.DelegateID
	case "job_watch":
		if op, _ := args["operation"].(string); op == "create" {
			return payload.WatchID
		}
	}
	return ""
}

func extractNestedMedia(args map[string]any, result tool.ExecResult) *NestedMedia {
	if result.IsError || len(result.ImageData) == 0 {
		return nil
	}
	sourcePath := result.ImageSourcePath
	if sourcePath == "" {
		sourcePath, _ = args["file_path"].(string)
	}
	return &NestedMedia{
		Data:       slices.Clone(result.ImageData),
		MediaType:  result.ImageMediaType,
		Prompt:     result.ImagePrompt,
		SourcePath: sourcePath,
	}
}

// applyForwardedMedia attaches at most one image or PDF payload onto an outer
// run_code ExecResult, preserving ImageSourcePath for downstream vision
// descriptions. It returns false without modifying outer when media is empty or
// outer already carries an image attachment.
func applyForwardedMedia(outer *tool.ExecResult, media *NestedMedia) bool {
	if outer == nil || media == nil || len(media.Data) == 0 || len(outer.ImageData) > 0 {
		return false
	}
	outer.ImageData = media.Data
	outer.ImageMediaType = media.MediaType
	outer.ImagePrompt = media.Prompt
	outer.ImageSourcePath = media.SourcePath
	return true
}

type codeSettledJobsPayload struct {
	Jobs []NestedSettledJob `json:"jobs"`
}

func normalizeSettledJobs(jobs []NestedSettledJob) []NestedSettledJob {
	if len(jobs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(jobs))
	out := make([]NestedSettledJob, 0, len(jobs))
	for _, j := range jobs {
		id := strings.TrimSpace(j.JobID)
		status := strings.TrimSpace(j.Status)
		if id == "" || seen[id] || !jobstore.Status(status).IsTerminal() {
			continue
		}
		seen[id] = true
		out = append(out, NestedSettledJob{JobID: id, Status: status})
	}
	return out
}

// FormatCodeSettledJobsFooter renders the canonical non-truncatable footer
// appended to an outer run_code result so outer-round job settlement can verify
// which terminal jobs were actually surfaced to the model.
func FormatCodeSettledJobsFooter(jobs []NestedSettledJob) string {
	valid := normalizeSettledJobs(jobs)
	if len(valid) == 0 {
		return ""
	}
	b, err := json.Marshal(codeSettledJobsPayload{Jobs: valid})
	if err != nil {
		return ""
	}
	return codeSettledJobsFooterPrefix + string(b)
}

// ParseCodeSettledJobsFooter parses the trailing structured settled-jobs footer
// from an outer run_code Output string, returning nil when absent or truncated.
func ParseCodeSettledJobsFooter(output string) []NestedSettledJob {
	trimmed := strings.TrimRight(output, "\r\n")
	_, raw, ok := strings.CutLast(trimmed, codeSettledJobsFooterPrefix)
	if !ok {
		// Also accept a footer that begins at offset 0 when output had no prefix body.
		raw, ok = strings.CutPrefix(trimmed, "[code_settled_jobs] ")
		if !ok {
			return nil
		}
	}
	if strings.ContainsAny(raw, "\r\n") {
		return nil
	}
	var payload codeSettledJobsPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil
	}
	return normalizeSettledJobs(payload.Jobs)
}

// outputSurfacedSettledJob reports whether the cell's model-facing output body
// (excluding the trailing workspace manifest) actually surfaced both the job ID
// and its terminal status, rather than keeping the polled status internal.
func outputSurfacedSettledJob(output, workspaceManifest, jobID, status string) bool {
	body := output
	if workspaceManifest != "" {
		body = strings.TrimSuffix(body, workspaceManifest)
	}
	jobID = strings.TrimSpace(jobID)
	status = strings.TrimSpace(status)
	if jobID == "" || status == "" {
		return false
	}
	return strings.Contains(body, jobID) && strings.Contains(body, status)
}

// attachCodeSettledJobs records host-trusted settled terminal jobs onto an
// outer run_code ToolState AND appends the non-truncatable structured footer to
// Output/FullOutput. Both must survive persistence for outer-round settlement
// to consume the pending job notification.
func attachCodeSettledJobs(res *tool.ExecResult, jobs []NestedSettledJob) {
	if res == nil {
		return
	}
	valid := normalizeSettledJobs(jobs)
	if len(valid) == 0 {
		return
	}
	footer := FormatCodeSettledJobsFooter(valid)
	if footer == "" {
		return
	}
	state := map[string]any{}
	if len(res.ToolState) > 0 {
		_ = json.Unmarshal(res.ToolState, &state)
	}
	state["settled_jobs"] = valid
	if b, err := json.Marshal(state); err == nil {
		res.ToolState = b
	}
	res.Output += footer
	if res.FullOutput != "" {
		res.FullOutput += footer
	}
}

// runCodeSettledJobIDs returns the terminal job IDs that an outer run_code
// result may settle. Settlement is strictly conservative: the outer cell must
// have succeeded (!IsError), host-trusted ToolState must record the observed
// terminal (job_id, status), AND the persisted Output must end with the intact
// structured footer naming the exact same (job_id, status).
func runCodeSettledJobIDs(result tool.ExecResult) []string {
	if result.IsError || len(result.ToolState) == 0 {
		return nil
	}
	var state struct {
		SettledJobs []NestedSettledJob `json:"settled_jobs"`
	}
	if err := json.Unmarshal(result.ToolState, &state); err != nil {
		return nil
	}
	trusted := normalizeSettledJobs(state.SettledJobs)
	if len(trusted) == 0 {
		return nil
	}
	surfaced := ParseCodeSettledJobsFooter(result.Output)
	if len(surfaced) == 0 {
		return nil
	}
	surfacedStatus := make(map[string]string, len(surfaced))
	for _, j := range surfaced {
		surfacedStatus[j.JobID] = j.Status
	}
	var ids []string
	for _, j := range trusted {
		if surfacedStatus[j.JobID] == j.Status {
			ids = append(ids, j.JobID)
		}
	}
	return ids
}

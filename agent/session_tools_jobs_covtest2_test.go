package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// TestCovMarshalBoundedJSON covers marshalBoundedJSON.
func TestCovMarshalBoundedJSON2(t *testing.T) {
	t.Parallel()
	// Successful marshal within bounds.
	got, err := marshalBoundedJSON(map[string]any{"key": "val"}, 1000)
	if err != nil {
		t.Fatalf("marshalBoundedJSON: %v", err)
	}
	if got != `{"key":"val"}` {
		t.Fatalf("bounded JSON = %q, want compact object", got)
	}

	// Exceeds bounds — error.
	_, err = marshalBoundedJSON(map[string]any{"key": "val"}, 5)
	if err == nil {
		t.Fatal("exceeding bounds should return error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error should mention exceeds: %v", err)
	}

	// maxChars=0 — no bounding.
	got, err = marshalBoundedJSON(map[string]any{"key": "val"}, 0)
	if err != nil || got != `{"key":"val"}` {
		t.Fatalf("maxChars=0 should not bound: %q %v", got, err)
	}

	// Marshal error — unmarshallable type.
	_, err = marshalBoundedJSON(make(chan int), 1000)
	if err == nil {
		t.Fatal("channel should cause marshal error")
	}
}

// TestCovMarshalBoundedJSONWithFit covers marshalBoundedJSONWithFit.
func TestCovMarshalBoundedJSONWithFit2(t *testing.T) {
	t.Parallel()
	// Fits within bounds.
	got, fits, err := marshalBoundedJSONWithFit(map[string]any{"k": "v"}, 1000)
	if err != nil || !fits || got != `{"k":"v"}` {
		t.Fatalf("should fit: got=%q fits=%v err=%v", got, fits, err)
	}

	// Does not fit.
	got, fits, err = marshalBoundedJSONWithFit(map[string]any{"k": "v"}, 5)
	if err != nil || fits || got != "" {
		t.Fatalf("should not fit: got=%q fits=%v err=%v", got, fits, err)
	}

	// maxChars<=0 — always fits.
	got, fits, err = marshalBoundedJSONWithFit(map[string]any{"k": "v"}, -1)
	if err != nil || !fits || got != `{"k":"v"}` {
		t.Fatalf("negative maxChars = (%q, %v, %v), want exact JSON fit", got, fits, err)
	}

	// Marshal error.
	_, _, err = marshalBoundedJSONWithFit(make(chan int), 1000)
	if err == nil {
		t.Fatal("channel should cause marshal error")
	}
}

// TestCovSessionJobManager covers sessionJobManager.
func TestCovSessionJobManager(t *testing.T) {
	t.Parallel()
	// nil session — error.
	_, err := sessionJobManager(nil)
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("nil session: %v", err)
	}

	// nil jobManager — error.
	s := &Session{}
	_, err = sessionJobManager(s)
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("nil jm: %v", err)
	}

	// Valid — returns jm.
	jm := newTestJM(t)
	s2 := &Session{jobManager: jm}
	got, err := sessionJobManager(s2)
	if err != nil || got != jm {
		t.Fatalf("valid session: got=%v err=%v", got, err)
	}
}

// TestCovSessionRunningJobIDs covers sessionRunningJobIDs.
func TestCovSessionRunningJobIDs(t *testing.T) {
	t.Parallel()
	// nil session — nil.
	if got := sessionRunningJobIDs(nil); got != nil {
		t.Fatal("nil session should return nil")
	}

	// No jobManager — nil.
	s := &Session{}
	if got := sessionRunningJobIDs(s); got != nil {
		t.Fatal("no jm should return nil")
	}

	// JobManager with no running jobs — nil.
	jm := newTestJM(t)
	s2 := &Session{jobManager: jm}
	if got := sessionRunningJobIDs(s2); got != nil {
		t.Fatalf("no running jobs should return nil, got %v", got)
	}

	// With a running job — returns its ID.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	ids := sessionRunningJobIDs(s2)
	if len(ids) != 1 || ids[0] != rec.JobID {
		t.Fatalf("running job IDs = %v, want [%s]", ids, rec.JobID)
	}
}

// TestCovJobStatusArrayArg covers jobStatusArrayArg: all valid/invalid statuses.
func TestCovJobStatusArrayArg2(t *testing.T) {
	t.Parallel()
	// Not present — nil, no error.
	statuses, err := jobStatusArrayArg(map[string]any{}, "status")
	if err != nil || statuses != nil {
		t.Fatalf("not present: statuses=%v err=%v", statuses, err)
	}

	// Wrong type — error.
	_, err = jobStatusArrayArg(map[string]any{"status": "not-array"}, "status")
	if err == nil || !strings.Contains(err.Error(), "must be an array") {
		t.Fatalf("wrong type: %v", err)
	}

	// Valid statuses.
	statuses, err = jobStatusArrayArg(map[string]any{"status": []any{"running", "completed"}}, "status")
	if err != nil {
		t.Fatalf("valid statuses: %v", err)
	}
	if want := []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}; !reflect.DeepEqual(statuses, want) {
		t.Fatalf("statuses = %v, want %v", statuses, want)
	}

	// Invalid status value.
	_, err = jobStatusArrayArg(map[string]any{"status": []any{"invalid_status"}}, "status")
	if err == nil || !strings.Contains(err.Error(), "invalid job status") {
		t.Fatalf("invalid status: %v", err)
	}

	// All valid status values.
	validStatuses := []any{
		"running", "idle", "settling", "stopping", "closed",
		"completed", "command_exited_nonzero", "command_killed",
		"failed", "exhausted", "cancelled", "stopped",
	}
	statuses, err = jobStatusArrayArg(map[string]any{"status": validStatuses}, "status")
	if err != nil {
		t.Fatalf("all valid: %v", err)
	}
	wantStatuses := []jobstore.Status{
		jobstore.StatusRunning, jobstore.Status("idle"), jobstore.Status("settling"),
		jobstore.Status("stopping"), jobstore.Status("closed"), jobstore.StatusCompleted,
		jobstore.StatusCommandExitedNonzero, jobstore.StatusCommandKilled,
		jobstore.StatusFailed, jobstore.StatusExhausted, jobstore.StatusCancelled,
		jobstore.StatusStopped,
	}
	if !reflect.DeepEqual(statuses, wantStatuses) {
		t.Fatalf("all statuses = %v, want %v", statuses, wantStatuses)
	}

	// Wrong-typed element — named error, not fmt.Sprint noise.
	for _, bad := range []any{float64(1), true, nil, map[string]any{"status": "running"}} {
		_, err = jobStatusArrayArg(map[string]any{"status": []any{bad}}, "status")
		if err == nil || !strings.Contains(err.Error(), "status values must be strings") {
			t.Fatalf("wrong-typed element %#v: err = %v", bad, err)
		}
	}
}

// TestCovJobTypeArrayArg covers jobTypeArrayArg.
func TestCovJobTypeArrayArg2(t *testing.T) {
	t.Parallel()
	// Not present — nil.
	types, err := jobTypeArrayArg(map[string]any{}, "type")
	if err != nil || types != nil {
		t.Fatalf("not present: types=%v err=%v", types, err)
	}

	// Wrong type — error.
	_, err = jobTypeArrayArg(map[string]any{"type": "not-array"}, "type")
	if err == nil || !strings.Contains(err.Error(), "must be an array") {
		t.Fatalf("wrong type: %v", err)
	}

	// Valid types.
	types, err = jobTypeArrayArg(map[string]any{"type": []any{"shell", "delegate"}}, "type")
	if err != nil {
		t.Fatalf("valid types: %v", err)
	}
	if want := []jobstore.JobType{jobstore.JobShell, jobstore.JobType(delegateResourceType)}; !reflect.DeepEqual(types, want) {
		t.Fatalf("types = %v, want %v", types, want)
	}

	// Invalid type.
	_, err = jobTypeArrayArg(map[string]any{"type": []any{"invalid_type"}}, "type")
	if err == nil || !strings.Contains(err.Error(), "invalid job type") {
		t.Fatalf("invalid type: %v", err)
	}

	// Wrong-typed element — named error, not fmt.Sprint noise.
	for _, bad := range []any{float64(1), true, nil, map[string]any{"type": "shell"}} {
		_, err = jobTypeArrayArg(map[string]any{"type": []any{bad}}, "type")
		if err == nil || !strings.Contains(err.Error(), "type values must be strings") {
			t.Fatalf("wrong-typed element %#v: err = %v", bad, err)
		}
	}
}

// ---- session_queue.go pure functions ----

// TestCovSteeringMessageToLLM covers steeringMessageToLLM.
func TestCovSteeringMessageToLLM(t *testing.T) {
	t.Parallel()
	// Text-only — llm.User(text).
	msg := (&Session{}).steeringMessageToLLM(steeringMessage{Text: "hello"})
	if msg.Role != llm.RoleUser {
		t.Fatalf("role = %q, want %q", msg.Role, llm.RoleUser)
	}
	if len(msg.Content) != 1 || msg.Content[0].Text != "hello" {
		t.Fatalf("content mismatch: %+v", msg.Content)
	}

	// With images — multi-part message.
	msg = (&Session{}).steeringMessageToLLM(steeringMessage{
		Text:   "see this",
		Images: []ImageAttachment{{MediaType: "image/png", Data: []byte("data")}},
	})
	if msg.Role != llm.RoleUser {
		t.Fatalf("role = %q, want %q", msg.Role, llm.RoleUser)
	}
	want := llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "see this"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte("data")}},
	}}
	if !reflect.DeepEqual(msg, want) {
		t.Fatalf("image message = %#v, want %#v", msg, want)
	}
}

// TestCovRouteSystemNotification covers routeSystemNotification.
func TestCovRouteSystemNotification(t *testing.T) {
	t.Parallel()
	// nil session — false.
	var s *Session
	if s.routeSystemNotification("sess_1", "msg") {
		t.Fatal("nil session should return false")
	}

	// Empty receiverSessionID — false.
	s2 := &Session{}
	if s2.routeSystemNotification("", "msg") {
		t.Fatal("empty receiver should return false")
	}

	// Whitespace receiverSessionID — false.
	if s2.routeSystemNotification("  ", "msg") {
		t.Fatal("whitespace receiver should return false")
	}

	// Same session ID — should enqueue system notification.
	// This requires a full session setup; the nil-fields path would panic
	// on enqueueSystemNotification -> trySteerWithProvenanceAndNotify.
	// Test the descendant lookup path with no descendants — false (no parent router).
	s3 := &Session{id: "sess_3"}
	if s3.routeSystemNotification("other_session", "msg") {
		t.Fatal("non-matching session with no descendants/parent should return false")
	}

	// With parent system notification router.
	called := false
	s4 := &Session{id: "sess_4"}
	s4.cfg.spawn.parentSystemNotification = func(receiver, msg string) bool {
		if receiver != "ancestor_session" || msg != "msg" {
			t.Fatalf("parent router arguments = (%q, %q)", receiver, msg)
		}
		called = true
		return true
	}
	if !s4.routeSystemNotification("ancestor_session", "msg") {
		t.Fatal("parent router should return true")
	}
	if !called {
		t.Fatal("parent router should be called")
	}
}

// TestCovWrapHookContext covers wrapHookContext.
func TestCovWrapHookContext2(t *testing.T) {
	t.Parallel()
	got := wrapHookContext("additional context")
	if !strings.Contains(got, "<SYSTEM-REMINDER>") || !strings.Contains(got, "additional context") {
		t.Fatalf("wrapHookContext: %q", got)
	}
	if !strings.HasSuffix(got, "</SYSTEM-REMINDER>") {
		t.Fatalf("should end with closing tag: %q", got)
	}
}

// TestCovInterruptDrainConfig covers interruptDrainConfig: the pure function that decides whether
// an interrupted turn may drain the queue head.
func TestCovInterruptDrainConfig(t *testing.T) {
	t.Parallel()
	rootCtx := context.Background()
	ctx := WithQueuedInputDrainOnInterrupt(context.Background(), rootCtx)

	// No drain config in context — false.
	_, ok := interruptDrainConfig(context.Background(), context.Canceled)
	if ok {
		t.Fatal("no drain config should return false")
	}

	// context.Canceled (bare) with drain config — should drain.
	_, ok = interruptDrainConfig(ctx, context.Canceled)
	if !ok {
		t.Fatal("bare context.Canceled with drain config should drain")
	}

	// context.DeadlineExceeded — should NOT drain.
	_, ok = interruptDrainConfig(ctx, context.DeadlineExceeded)
	if ok {
		t.Fatal("deadline exceeded should not drain")
	}

	// nil error — should NOT drain (no error to classify).
	_, ok = interruptDrainConfig(ctx, nil)
	if ok {
		t.Fatal("nil error should not drain")
	}

	// rootCtx canceled — should NOT drain.
	canceledRoot, cancel := context.WithCancel(rootCtx)
	ctx2 := WithQueuedInputDrainOnInterrupt(context.Background(), canceledRoot)
	cancel()
	_, ok = interruptDrainConfig(ctx2, context.Canceled)
	if ok {
		t.Fatal("canceled root should not drain")
	}
}

// TestCovNextTurnContext covers queuedInputDrainConfig.nextTurnContext.
func TestCovNextTurnContext2(t *testing.T) {
	t.Parallel()
	rootCtx := context.Background()

	// No nextCtx factory — returns rootCtx.
	cfg := queuedInputDrainConfig{rootCtx: rootCtx}
	if cfg.nextTurnContext() != rootCtx {
		t.Fatal("nil nextCtx should return rootCtx")
	}

	// nextCtx returns nil — returns rootCtx.
	cfg.nextCtx = func(ctx context.Context) (context.Context, context.CancelFunc) {
		return nil, nil
	}
	if cfg.nextTurnContext() != rootCtx {
		t.Fatal("nil next should return rootCtx")
	}

	// nextCtx returns non-nil — returns that context.
	childCtx, childCancel := context.WithCancel(rootCtx)
	cfg.nextCtx = func(ctx context.Context) (context.Context, context.CancelFunc) {
		if ctx != rootCtx {
			t.Fatal("nextCtx should receive rootCtx")
		}
		return childCtx, childCancel
	}
	if cfg.nextTurnContext() != childCtx {
		t.Fatal("non-nil next should return child context")
	}
	childCancel()
}

// TestCovHasPendingSteering covers hasPendingSteering.
func TestCovHasPendingSteering(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.hasPendingSteering() {
		t.Fatal("empty should be false")
	}

	s.mu.Lock()
	s.inbox.ReplaceSteering([]steeringMessage{{Text: "msg"}})
	s.mu.Unlock()

	if !s.hasPendingSteering() {
		t.Fatal("with steering should be true")
	}
}

// TestCovHasPendingUserSteering covers hasPendingUserSteering.
func TestCovHasPendingUserSteering(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// No steering — false.
	if s.hasPendingUserSteering() {
		t.Fatal("no steering should be false")
	}

	// Only daemon steering — false.
	s.mu.Lock()
	s.inbox.ReplaceSteering([]steeringMessage{{Text: "daemon msg"}})
	s.mu.Unlock()
	if s.hasPendingUserSteering() {
		t.Fatal("daemon-only steering should be false")
	}

	// With user steering — true.
	s.mu.Lock()
	s.inbox.AppendSteering(steeringMessage{Text: "user msg", Source: events.SteeringSourceUser})
	s.mu.Unlock()
	if !s.hasPendingUserSteering() {
		t.Fatal("user steering should be true")
	}
}

// TestCovPrependSteering covers prependSteering.
func TestCovPrependSteering(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Empty entries — no-op.
	s.prependSteering(nil)
	if s.hasPendingSteering() {
		t.Fatal("nil entries should be no-op")
	}

	// Prepend entries.
	entries := []steeringMessage{{Text: "first"}, {Text: "second"}}
	s.prependSteering(entries)
	s.mu.Lock()
	if len(s.inbox.SteeringSnapshot()) != 2 {
		t.Fatalf("want 2 entries, got %d", len(s.inbox.SteeringSnapshot()))
	}
	if s.inbox.SteeringSnapshot()[0].Text != "first" || s.inbox.SteeringSnapshot()[1].Text != "second" {
		t.Fatalf("order mismatch: %+v", s.inbox.SteeringSnapshot())
	}
	s.mu.Unlock()
}

// TestCovSteeringQueueSnapshot covers SteeringQueueSnapshot.
func TestCovSteeringQueueSnapshot(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Empty — nil.
	if got := s.SteeringQueueSnapshot(); got != nil {
		t.Fatal("empty should return nil")
	}

	// With entries.
	s.mu.Lock()
	s.inbox.ReplaceSteering([]steeringMessage{{Text: "msg1", Images: []ImageAttachment{{MediaType: "image/png"}}}, {Text: "msg2"}})
	s.mu.Unlock()

	entries := s.SteeringQueueSnapshot()
	if len(entries) != 2 {
		t.Fatalf("want 2 entries, got %d", len(entries))
	}
	if entries[0].Text != "msg1" || len(entries[0].Images) != 1 {
		t.Fatalf("entry 0 mismatch: %+v", entries[0])
	}
	if entries[1].Text != "msg2" {
		t.Fatalf("entry 1 text: %q", entries[1].Text)
	}

	// Verify it's a copy — mutating should not affect original.
	entries[0].Text = "modified"
	s.mu.Lock()
	if s.inbox.SteeringSnapshot()[0].Text == "modified" {
		t.Fatal("snapshot should be a copy")
	}
	s.mu.Unlock()
}

// TestCovPendingQueueDepth covers pendingQueueDepth.
func TestCovPendingQueueDepth(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// No client mutations, no queue — 0.
	if got := s.pendingQueueDepth(); got != 0 {
		t.Fatalf("empty: got %d", got)
	}

	// With input queue but no held queue.
	s.mu.Lock()
	s.inbox.ReflectClientInput([]queuedInput{{ID: "q1", Text: "msg1"}})
	s.mu.Unlock()
	if got := s.pendingQueueDepth(); got != 1 {
		t.Fatalf("with queue: got %d, want 1", got)
	}
}

// TestCovQueueDepth covers queueDepth.
func TestCovQueueDepth(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.queueDepth(); got != 0 {
		t.Fatalf("empty: got %d", got)
	}

	s.mu.Lock()
	s.inbox.ReflectClientInput([]queuedInput{{ID: "q1"}, {ID: "q2"}})
	s.mu.Unlock()
	if got := s.queueDepth(); got != 2 {
		t.Fatalf("with 2: got %d", got)
	}
}

// TestCovDelegateSendResultFormat covers formatDelegateSend.
func TestCovDelegateSendResultFormat(t *testing.T) {
	t.Parallel()
	output := "hello"
	out := delegateSendResult{
		DelegateID: "dlg_1",
		Action:     "delivered",
		Status:     "completed",
		Output:     &output,
	}
	formatted := formatDelegateSend(out)
	if !strings.Contains(formatted, "hello") {
		t.Fatal("should contain output")
	}
	if !strings.Contains(formatted, "delegate_id dlg_1") {
		t.Fatal("should contain delegate_id")
	}
	if !strings.Contains(formatted, "delivered") {
		t.Fatal("should contain action")
	}
	if !strings.Contains(formatted, "completed") {
		t.Fatal("should contain status")
	}

	// With warnings.
	out.Warnings = []string{"warn1", "warn2"}
	formatted = formatDelegateSend(out)
	if !strings.Contains(formatted, "warning: warn1") || !strings.Contains(formatted, "warning: warn2") {
		t.Fatalf("should contain warnings: %q", formatted)
	}

	// With structured result.
	out.StructuredResult = map[string]any{"key": "val"}
	valid := true
	out.StructuredResultValid = &valid
	formatted = formatDelegateSend(out)
	if !strings.Contains(formatted, "structured_result") {
		t.Fatalf("should contain structured_result: %q", formatted)
	}
}

// TestCovDecodeDelegateArgs covers decodeDelegateArgs: validation branches.
func TestCovDecodeDelegateArgs2(t *testing.T) {
	t.Parallel()
	// Valid minimal.
	a, err := decodeDelegateArgs(map[string]any{"prompt": "do work"})
	if err != nil {
		t.Fatalf("minimal: %v", err)
	}
	if a.Task != "do work" {
		t.Fatalf("task = %q", a.Task)
	}

	// sandbox_net as non-boolean — error.
	_, err = decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": "false"})
	if err == nil || !strings.Contains(err.Error(), "sandbox_net must be a JSON boolean") {
		t.Fatalf("non-bool sandbox_net: %v", err)
	}

	// sandbox_net as true.
	a, err = decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": true})
	if err != nil {
		t.Fatalf("sandbox_net true: %v", err)
	}
	if a.SandboxNet == nil || !*a.SandboxNet {
		t.Fatal("sandbox_net should be true")
	}

	// sandbox_net as false.
	a, err = decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": false})
	if err != nil {
		t.Fatalf("sandbox_net false: %v", err)
	}
	if a.SandboxNet == nil || *a.SandboxNet {
		t.Fatal("sandbox_net should be false")
	}

	// sandbox_net absent — nil (inherit).
	a, err = decodeDelegateArgs(map[string]any{"prompt": "p"})
	if err != nil {
		t.Fatalf("absent sandbox_net: %v", err)
	}
	if a.SandboxNet != nil {
		t.Fatal("absent sandbox_net should be nil")
	}

	// delegation_allowance negative — error.
	_, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": -1})
	if err == nil || !strings.Contains(err.Error(), "must be non-negative") {
		t.Fatalf("negative allowance: %v", err)
	}

	// delegation_allowance positive — OK.
	a, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": 3})
	if err != nil {
		t.Fatalf("positive allowance: %v", err)
	}
	if a.DelegationAllowance == nil || *a.DelegationAllowance != 3 {
		t.Fatalf("allowance = %v, want 3", a.DelegationAllowance)
	}

	// delegation_allowance zero — an explicit leaf, distinct from absent.
	a, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": 0})
	if err != nil {
		t.Fatalf("zero allowance: %v", err)
	}
	if a.DelegationAllowance == nil || *a.DelegationAllowance != 0 {
		t.Fatalf("zero allowance should be an explicit 0, got %v", a.DelegationAllowance)
	}

	// result_schema present.
	a, err = decodeDelegateArgs(map[string]any{"prompt": "p", "result_schema": map[string]any{"type": "object"}})
	if err != nil {
		t.Fatalf("result_schema: %v", err)
	}
	if a.ResultSchema == nil {
		t.Fatal("result_schema should be set")
	}

	// Full args.
	a, err = decodeDelegateArgs(map[string]any{
		"prompt":               "work",
		"agent_type":           "researcher",
		"model":                "gpt-5",
		"reasoning_effort":     "high",
		"watch_parent":         true,
		"isolation":            "worktree",
		"sandbox":              "bwrap",
		"sandbox_net":          false,
		"delegation_allowance": 2,
	})
	if err != nil {
		t.Fatalf("full args: %v", err)
	}
	if a.AgentType != "researcher" || a.Model != "gpt-5" || a.ReasoningEffort != "high" {
		t.Fatalf("fields mismatch: %+v", a)
	}
	if !a.WatchParent || a.Isolation != "worktree" || a.Sandbox != "bwrap" {
		t.Fatalf("more fields mismatch: %+v", a)
	}
}

// TestCovConsumeTerminalJobNotification covers consumeTerminalJobNotification:
// the nil/empty guards, durable consumption, wake removal and forwarding.
func TestCovConsumeTerminalJobNotification(t *testing.T) {
	t.Parallel()
	t.Run("guards", func(t *testing.T) {
		var calls []string
		jm := &jobManager{
			sessionID:   "jm_session",
			appendEvent: func(jobstore.Event) error { calls = append(calls, "append"); return nil },
			consume:     func(string) { calls = append(calls, "consume") },
			forward:     func(jobstore.Event) error { calls = append(calls, "forward"); return nil },
		}
		jm.parentJobID = "job_parent"
		// nil jm — no-op.
		var nilJM *jobManager
		if markErr, forwardErr := nilJM.consumeTerminalJobNotification("my_session", &jobstore.JobRecord{TerminalGen: "gen_1"}); markErr != nil || forwardErr != nil {
			t.Fatalf("nil manager = (%v, %v), want no errors", markErr, forwardErr)
		}
		// nil rec — no-op.
		if markErr, forwardErr := jm.consumeTerminalJobNotification("my_session", nil); markErr != nil || forwardErr != nil {
			t.Fatalf("nil record = (%v, %v), want no errors", markErr, forwardErr)
		}
		// Empty TerminalGen — no-op.
		if markErr, forwardErr := jm.consumeTerminalJobNotification("my_session", &jobstore.JobRecord{TerminalGen: ""}); markErr != nil || forwardErr != nil {
			t.Fatalf("empty TerminalGen = (%v, %v), want no errors", markErr, forwardErr)
		}
		// Non-terminal status — no-op.
		if markErr, forwardErr := jm.consumeTerminalJobNotification("my_session", &jobstore.JobRecord{
			TerminalGen: "gen_1",
			Status:      jobstore.StatusRunning,
		}); markErr != nil || forwardErr != nil {
			t.Fatalf("non-terminal status = (%v, %v), want no errors", markErr, forwardErr)
		}
		// NotifyState != NotifyPending/NotifyNotArmed — no-op.
		if markErr, forwardErr := jm.consumeTerminalJobNotification("my_session", &jobstore.JobRecord{
			TerminalGen: "gen_1",
			Status:      jobstore.StatusCompleted,
			NotifyState: jobstore.NotifyDelivered,
		}); markErr != nil || forwardErr != nil {
			t.Fatalf("delivered state = (%v, %v), want no errors", markErr, forwardErr)
		}
		// Different owner session — no-op.
		if markErr, forwardErr := jm.consumeTerminalJobNotification("my_session", &jobstore.JobRecord{
			TerminalGen:    "gen_1",
			Status:         jobstore.StatusCompleted,
			NotifyState:    jobstore.NotifyPending,
			OwnerSessionID: "other_session",
		}); markErr != nil || forwardErr != nil {
			t.Fatalf("different owner = (%v, %v), want no errors", markErr, forwardErr)
		}
		// Empty owner falls back to the manager's session — no-op for another reader.
		if markErr, forwardErr := jm.consumeTerminalJobNotification("my_session", &jobstore.JobRecord{
			TerminalGen: "gen_1",
			Status:      jobstore.StatusCompleted,
			NotifyState: jobstore.NotifyPending,
		}); markErr != nil || forwardErr != nil {
			t.Fatalf("fallback owner mismatch = (%v, %v), want no errors", markErr, forwardErr)
		}
		if len(calls) != 0 {
			t.Fatalf("guard cases touched manager state: %v", calls)
		}
	})

	t.Run("consumes pending generation durably", func(t *testing.T) {
		// An owner read consumes the pending generation durably and clears its wake.
		jm := newTestJM(t)
		jobID := "job_" + jm.sessionID + "_consume"
		seedOwnedDurablePending(t, jm, jobID, jobstore.JobShell)
		rec := loadShellRecord(t, jm, jobID)
		wantGen := rec.TerminalGen
		var consumedID string
		jm.consume = func(id string) { consumedID = id }
		markErr, forwardErr := jm.consumeTerminalJobNotification(jm.sessionID, rec)
		if markErr != nil || forwardErr != nil {
			t.Fatalf("consume = (%v, %v), want no errors", markErr, forwardErr)
		}
		if rec.NotifyState != jobstore.NotifyConsumed || consumedID != jobID {
			t.Fatalf("consumed state/callback = (%q, %q), want (%q, %q)", rec.NotifyState, consumedID, jobstore.NotifyConsumed, jobID)
		}
		if durable := loadShellRecord(t, jm, jobID); durable.NotifyState != jobstore.NotifyConsumed {
			t.Fatalf("durable notify state = %q, want consumed", durable.NotifyState)
		}
		evs, err := jm.store.LoadEvents()
		if err != nil {
			t.Fatalf("load events: %v", err)
		}
		consumed := 0
		for _, ev := range evs {
			if ev.Kind == jobstore.EventJobNotificationConsumed && ev.JobID == jobID {
				consumed++
				if !ev.TS.Equal(jm.now()) || ev.TerminalGen != wantGen {
					t.Fatalf("consumed event = %+v, want manager clock and terminal generation", ev)
				}
			}
		}
		if consumed != 1 {
			t.Fatalf("durable consumed events = %d, want 1", consumed)
		}
	})

	t.Run("settles not armed record under fallback owner", func(t *testing.T) {
		jm := newTestJM(t)
		appendPendingJobNotificationRecord(t, jm, jm.sessionID)
		rec := loadShellRecord(t, jm, "job_X")
		jobID := rec.JobID
		wantGen := rec.TerminalGen
		rec.NotifyState = jobstore.NotifyNotArmed
		rec.OwnerSessionID = ""
		var consumedID string
		jm.consume = func(id string) { consumedID = id }
		markErr, forwardErr := jm.consumeTerminalJobNotification(jm.sessionID, rec)
		if markErr != nil || forwardErr != nil {
			t.Fatalf("consume = (%v, %v), want no errors", markErr, forwardErr)
		}
		if rec.NotifyState != jobstore.NotifyConsumed || consumedID != jobID {
			t.Fatalf("consumed state/callback = (%q, %q), want (%q, %q)", rec.NotifyState, consumedID, jobstore.NotifyConsumed, jobID)
		}
		if durable := loadShellRecord(t, jm, jobID); durable.NotifyState != jobstore.NotifyConsumed {
			t.Fatalf("durable notify state = %q, want consumed", durable.NotifyState)
		}
		evs, err := jm.store.LoadEvents()
		if err != nil {
			t.Fatalf("load events: %v", err)
		}
		consumed := 0
		for _, ev := range evs {
			if ev.Kind != jobstore.EventJobNotificationConsumed {
				continue
			}
			consumed++
			if ev.JobID != jobID || ev.TerminalGen != wantGen || !ev.TS.Equal(jm.now()) {
				t.Fatalf("consumed event = %+v, want the record's generation at the manager clock", ev)
			}
		}
		if consumed != 1 {
			t.Fatalf("durable consumed events = %d, want 1", consumed)
		}
	})

	t.Run("settles append before wake removal and forwarding", func(t *testing.T) {
		jm := newTestJM(t)
		parent := newTestJM(t)
		appendPendingJobNotificationRecord(t, jm, jm.sessionID)
		rec := loadShellRecord(t, jm, "job_X")
		jobID := rec.JobID
		wantGen := rec.TerminalGen
		var order []string
		var stateAtAppend jobstore.NotifyState
		origAppend := jm.appendEvent
		jm.appendEvent = func(e jobstore.Event) error {
			order = append(order, "append")
			stateAtAppend = rec.NotifyState
			return origAppend(e)
		}
		var consumedID string
		jm.consume = func(id string) {
			order = append(order, "consume")
			consumedID = id
		}
		jm.parentJobID = "job_parent"
		jm.forward = func(e jobstore.Event) error {
			order = append(order, "forward")
			return parent.forwardEvent(e)
		}
		markErr, forwardErr := jm.consumeTerminalJobNotification(jm.sessionID, rec)
		if markErr != nil || forwardErr != nil {
			t.Fatalf("consume = (%v, %v), want no errors", markErr, forwardErr)
		}
		if stateAtAppend != jobstore.NotifyPending {
			t.Fatalf("record state during append = %q, want %q before mutation", stateAtAppend, jobstore.NotifyPending)
		}
		if rec.NotifyState != jobstore.NotifyConsumed || consumedID != jobID {
			t.Fatalf("consumed state/callback = (%q, %q), want (%q, %q)", rec.NotifyState, consumedID, jobstore.NotifyConsumed, jobID)
		}
		if !reflect.DeepEqual(order, []string{"append", "consume", "forward"}) {
			t.Fatalf("manager calls = %v, want append, consume, forward", order)
		}
		evs, err := parent.store.LoadEvents()
		if err != nil {
			t.Fatalf("load parent events: %v", err)
		}
		if len(evs) != 1 || evs[0].Kind != jobstore.EventJobNotificationConsumed || evs[0].JobID != jobID || evs[0].TerminalGen != wantGen || !evs[0].TS.Equal(jm.now()) {
			t.Fatalf("forwarded events = %+v, want the consumed event", evs)
		}
	})

	t.Run("reports mark and forward failures separately", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			appendFail  bool
			forwardFail bool
		}{
			{name: "append fails", appendFail: true},
			{name: "forward fails", forwardFail: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				jm := newTestJM(t)
				appendPendingJobNotificationRecord(t, jm, jm.sessionID)
				rec := loadShellRecord(t, jm, "job_X")
				jobID := rec.JobID
				appendErr := errors.New("injected append failure")
				forwardErr := errors.New("injected forward failure")
				var order []string
				var stateAtAppend jobstore.NotifyState
				origAppend := jm.appendEvent
				jm.appendEvent = func(e jobstore.Event) error {
					order = append(order, "append")
					stateAtAppend = rec.NotifyState
					if tc.appendFail {
						return appendErr
					}
					return origAppend(e)
				}
				jm.consume = func(id string) {
					if id != jobID {
						t.Errorf("wake removed for job %q, want %q", id, jobID)
					}
					order = append(order, "consume")
				}
				jm.parentJobID = "job_parent"
				jm.forward = func(jobstore.Event) error {
					order = append(order, "forward")
					if tc.forwardFail {
						return forwardErr
					}
					return nil
				}
				markErr, gotForwardErr := jm.consumeTerminalJobNotification(jm.sessionID, rec)
				if stateAtAppend != jobstore.NotifyPending {
					t.Fatalf("record state during append = %q, want %q before mutation", stateAtAppend, jobstore.NotifyPending)
				}
				if tc.appendFail {
					if !errors.Is(markErr, appendErr) || gotForwardErr != nil {
						t.Fatalf("consume errors = (%v, %v), want (%v, nil)", markErr, gotForwardErr, appendErr)
					}
					if rec.NotifyState != jobstore.NotifyPending {
						t.Fatalf("record state after failed append = %q, want %q", rec.NotifyState, jobstore.NotifyPending)
					}
					if !reflect.DeepEqual(order, []string{"append"}) {
						t.Fatalf("manager calls after failed append = %v, want only append", order)
					}
					return
				}
				if markErr != nil || !errors.Is(gotForwardErr, forwardErr) {
					t.Fatalf("consume errors = (%v, %v), want (nil, %v)", markErr, gotForwardErr, forwardErr)
				}
				if rec.NotifyState != jobstore.NotifyConsumed {
					t.Fatalf("record state after failed forward = %q, want %q", rec.NotifyState, jobstore.NotifyConsumed)
				}
				if !reflect.DeepEqual(order, []string{"append", "consume", "forward"}) {
					t.Fatalf("manager calls = %v, want append, consume, forward", order)
				}
			})
		}
	})
}

// TestConsumePersistedTerminalJobNotificationsReportsManagerFailures checks
// that the transcript-durable caller reports the manager's distinct settlement
// failures as session warnings and leaves the record in the state each failure
// produces.
func TestConsumePersistedTerminalJobNotificationsReportsManagerFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		appendFail         bool
		wantState          jobstore.NotifyState
		wantConsumedEvents int
		wantCalls          int
	}{
		{name: "mark failure leaves pending", appendFail: true, wantState: jobstore.NotifyPending, wantConsumedEvents: 0, wantCalls: 0},
		{name: "forward failure leaves consumed", wantState: jobstore.NotifyConsumed, wantConsumedEvents: 1, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSession(t)
			collect := drainEventsLossless(s)
			jm := s.jobManager
			jobID := "job_" + s.id + "_consume_failure"
			seedOwnedDurablePending(t, jm, jobID, jobstore.JobShell)
			rec := loadShellRecord(t, jm, jobID)
			wantGen := rec.TerminalGen
			forwardCalls := 0
			jm.parentJobID = "job_parent"
			jm.forward = func(jobstore.Event) error {
				forwardCalls++
				return errors.New("injected forward failure")
			}
			consumeCalls := 0
			origConsume := jm.consume
			jm.consume = func(id string) {
				consumeCalls++
				origConsume(id)
			}
			if tc.appendFail {
				failAppendN(jm, jobstore.EventJobNotificationConsumed, 1)
			}
			call := llm.ToolCallData{
				ID:        "status",
				Name:      "job_status",
				Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
			}
			state, err := json.Marshal(map[string]string{"job_id": jobID, "status": string(jobstore.StatusCompleted)})
			if err != nil {
				t.Fatalf("marshal job_status state: %v", err)
			}
			result := tool.ExecResult{ToolName: "job_status", CallID: call.ID, ToolState: state}
			s.consumePersistedTerminalJobNotifications([]llm.ToolCallData{call}, []tool.ExecResult{result})
			if durable := loadShellRecord(t, jm, jobID); durable.NotifyState != tc.wantState {
				t.Fatalf("terminal_notification_state = %q, want %q", durable.NotifyState, tc.wantState)
			}
			evs, err := jm.store.LoadEvents()
			if err != nil {
				t.Fatalf("load events: %v", err)
			}
			consumed := 0
			for _, ev := range evs {
				if ev.Kind == jobstore.EventJobNotificationConsumed && ev.JobID == jobID {
					consumed++
					if ev.TerminalGen != wantGen {
						t.Fatalf("consumed generation = %q, want %q", ev.TerminalGen, wantGen)
					}
				}
			}
			if consumed != tc.wantConsumedEvents {
				t.Fatalf("durable consumed events = %d, want %d", consumed, tc.wantConsumedEvents)
			}
			if forwardCalls != tc.wantCalls {
				t.Fatalf("forward calls = %d, want %d", forwardCalls, tc.wantCalls)
			}
			if consumeCalls != tc.wantCalls {
				t.Fatalf("wake removals = %d, want %d", consumeCalls, tc.wantCalls)
			}
			s.Close()
			warnings := 0
			for _, ev := range collect() {
				if ev.Kind == events.EventWarning {
					warnings++
				}
			}
			if warnings != 1 {
				t.Fatalf("warning events = %d, want 1", warnings)
			}
		})
	}
}

// TestCovProjectDelegateListItem is a helper test covering the projection
// of a stable delegate into a job list entry (used by job_list).
func TestCovProjectDelegateListItem(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	startedAt := now.Add(-10 * time.Second)
	endedAt := now.Add(-2 * time.Second)
	latestActivityAt := now.Add(-3 * time.Second)
	entry := projectDelegateListItem(now, delegateVisibleRow{
		depth: 2,
		snapshot: delegateSnapshot{
			id: "dlg_1", parentID: "dlg_parent", lifecycle: delegateLifecycleIdle,
			runStartedAt: startedAt, latestActivityAt: latestActivityAt,
			resumable: false, notResumableReason: "exhausted", transcriptRef: "local:child_1",
			descriptor: delegatestore.Descriptor{
				Description: "worker", OwnerSessionID: "owner", VisibleSessionID: "visible",
				Task: "do work", AgentType: "researcher", ResolvedModel: "model-x",
				Config: schema.ConfigSnapshot{ReasoningEffort: "high"},
			},
			lastOutcome: &delegatestore.Outcome{Reason: "budget", EndedAt: endedAt, ExhaustionBudget: delegatestore.ExhaustionBudgetTurns, ExhaustionLimit: 42},
		},
	})
	if entry.ID != "dlg_1" || entry.Kind != "delegate" || entry.Type != "delegate" || entry.Status != string(delegateLifecycleIdle) || entry.Description != "worker" || entry.OwnerSessionID != "owner" || entry.VisibleToSessionID != "visible" {
		t.Fatalf("projected identity = %+v", entry)
	}
	if entry.TranscriptRef == nil || *entry.TranscriptRef != "local:child_1" || entry.Resumable == nil || *entry.Resumable || entry.NotResumableReason == nil || *entry.NotResumableReason != "exhausted" {
		t.Fatalf("projected resume fields = %+v", entry)
	}
	if entry.StartedAt != startedAt.Format(time.RFC3339Nano) || entry.DurationMS == nil || *entry.DurationMS != 8000 || entry.LastActivity == nil || *entry.LastActivity != latestActivityAt.Format(time.RFC3339Nano) || !entry.LatestActivitySortAt.Equal(latestActivityAt) {
		t.Fatalf("projected timing = %+v", entry)
	}
	if entry.Depth != 2 || entry.Task != "do work" || entry.AgentType != "researcher" || entry.Model != "model-x" || entry.ReasoningEffort != "high" || entry.ParentDelegateID == nil || *entry.ParentDelegateID != "dlg_parent" {
		t.Fatalf("projected delegate fields = %+v", entry)
	}
	if entry.Reason == nil || *entry.Reason != "budget" || entry.EndedAt == nil || *entry.EndedAt != endedAt.Format(time.RFC3339Nano) || entry.ExhaustionBudget != string(delegatestore.ExhaustionBudgetTurns) || entry.ExhaustionLimit != 42 {
		t.Fatalf("projected outcome = %+v", entry)
	}
}

// TestCovWithQueuedInputDrainOnInterruptHandler covers
// WithQueuedInputDrainOnInterruptHandler.
func TestCovWithQueuedInputDrainOnInterruptHandler(t *testing.T) {
	t.Parallel()
	rootCtx := context.Background()
	nextCalled := false
	nextCtx := func(ctx context.Context) (context.Context, context.CancelFunc) {
		nextCalled = true
		return context.WithCancel(ctx)
	}
	ctx := WithQueuedInputDrainOnInterruptHandler(context.Background(), rootCtx, nextCtx)
	cfg, ok := ctx.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok {
		t.Fatal("should set drain config")
	}
	if cfg.nextCtx == nil {
		t.Fatal("nextCtx should be set")
	}

	// Trigger nextCtx to verify it's wired.
	got := cfg.nextTurnContext()
	if !nextCalled {
		t.Fatal("nextCtx should have been called")
	}
	if got == nil {
		t.Fatal("should return non-nil context")
	}
}

// TestCovDeliverHookContext covers deliverHookContext.
func TestCovDeliverHookContext(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Empty text — no-op.
	s.deliverHookContext("")
	// Whitespace text — no-op.
	s.deliverHookContext("  ")
	// Valid text — should call steerKind (which calls trySteerEnqueue,
	// which needs s.mu and checks closingOrClosedLocked; bare Session
	// with no mu set will work since sync.Mutex zero value is usable).
	s.deliverHookContext("additional model context")
	s.mu.Lock()
	if len(s.inbox.SteeringSnapshot()) != 1 {
		t.Fatalf("should have 1 steering entry, got %d", len(s.inbox.SteeringSnapshot()))
	}
	if s.inbox.SteeringSnapshot()[0].Kind != events.SteeringKindHookContext {
		t.Fatalf("kind = %q, want %q", s.inbox.SteeringSnapshot()[0].Kind, events.SteeringKindHookContext)
	}
	s.mu.Unlock()
}

// TestCovAppendSteeringTurn covers appendSteeringTurn.
func TestCovAppendSteeringTurn(t *testing.T) {
	t.Parallel()
	s := &Session{id: "session_1", stream: newEventStream(2)}
	s.appendSteeringTurn("steer now", events.SteeringKindHookContext)
	if len(s.history) != 1 || s.history[0].Kind != schema.TurnSteering || s.history[0].SteeringKind != events.SteeringKindHookContext || s.history[0].Message.Text() != "steer now" {
		t.Fatalf("steering history = %+v", s.history)
	}
	// The turns recorded before the transcript attaches are the ones Attach
	// releases.
	held := s.recorder.Attach()
	if len(held) != 1 || held[0].SteeringKind != events.SteeringKindHookContext || held[0].Message.Text() != "steer now" {
		t.Fatalf("persisted steering queue = %+v", held)
	}
	event := <-s.Events()
	data, ok := event.Data.(events.SteeringInjectedData)
	if !ok || event.Kind != events.EventSteeringInjected || event.SessionID != "session_1" || data.Text != "steer now" || data.Kind != events.SteeringKindHookContext {
		t.Fatalf("steering event = %#v with data %#v", event, event.Data)
	}
}

// TestCovAppendSteeringTurnDurablyForOwner covers appendSteeringTurnDurablyForOwner: durable persistence, the owning turn, and failure ordering.
func TestCovAppendSteeringTurnDurablyForOwner(t *testing.T) {
	t.Run("persists before history", func(t *testing.T) {
		path := t.TempDir() + "/session.transcript.jsonl"
		writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "session_1"})
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		s := &Session{id: "session_1", transcript: writer, stream: newEventStream(1)}
		s.recorder.Attach()
		if err := s.appendSteeringTurnDurablyForOwner("durable steer", events.SteeringKindNotification, "turn_owner"); err != nil {
			t.Fatalf("appendSteeringTurnDurablyForOwner: %v", err)
		}
		if len(s.history) != 1 || s.history[0].Kind != schema.TurnSteering || s.history[0].SteeringKind != events.SteeringKindNotification || s.history[0].OwningTurnID != "turn_owner" || s.history[0].Message.Text() != "durable steer" {
			t.Fatalf("durable steering history = %+v", s.history)
		}
		loaded, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
		if err != nil {
			t.Fatalf("read persisted transcript: %v", err)
		}
		if len(loaded.Entries) != 1 {
			t.Fatalf("persisted entries = %d, want 1", len(loaded.Entries))
		}
		turn := loaded.Entries[0].Turn
		if turn.Kind != schema.TurnSteering || turn.SteeringKind != events.SteeringKindNotification || turn.OwningTurnID != "turn_owner" || turn.Message.Role != llm.RoleUser || turn.Message.Text() != "durable steer" {
			t.Fatalf("persisted durable turn = %+v", turn)
		}
	})

	t.Run("sync failure warns and skips history", func(t *testing.T) {
		path := t.TempDir() + "/failed.transcript.jsonl"
		fs := newAttentionFailNextSyncFS()
		writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: "session_fail"})
		if err != nil {
			t.Fatalf("NewWriterWithFS: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		fs.failNextSync()
		s := &Session{id: "session_fail", transcript: writer, stream: newEventStream(1)}
		s.recorder.Attach()
		err = s.appendSteeringTurnDurablyForOwner("must not enter history", events.SteeringKindNotification, "turn_owner")
		if err == nil || !strings.Contains(err.Error(), "injected attention resolution sync failure") {
			t.Fatalf("durable append error = %v", err)
		}
		if len(s.history) != 0 {
			t.Fatalf("failed durable append changed history: %+v", s.history)
		}
		event := <-s.Events()
		warning, ok := event.Data.(events.WarningData)
		wantWarning := events.WarningData{
			Message: "transcript write failed: sync transcript entry: injected attention resolution sync failure",
			Source:  "evener",
			Title:   "Evener error",
			Hint:    "Check the Evener session log and daemon state.",
		}
		if !ok || event.Kind != events.EventWarning || event.SessionID != "session_fail" || !reflect.DeepEqual(warning, wantWarning) {
			t.Fatalf("durable failure warning = %#v with data %#v", event, event.Data)
		}
	})
}

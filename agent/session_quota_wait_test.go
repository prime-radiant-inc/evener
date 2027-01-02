package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// usageLimitError is the provider's usage-limit 429 as the openai adapter
// classifies it: a quota failure that says when the allowance returns.
func usageLimitError(t *testing.T, provider string, resetAt time.Time) error {
	t.Helper()
	body := map[string]any{"error": map[string]any{
		"type":      "usage_limit_reached",
		"message":   "The usage limit has been reached",
		"resets_at": json.Number(strconv.FormatInt(resetAt.Unix(), 10)),
	}}
	err := llm.ErrorFromHTTPStatus(provider, 429, "responses.create(stream) failed", body, nil)
	if got, ok := llm.UsageLimitResetAt(err); llm.Kind(err) != llm.KindQuotaExceeded || !ok || !got.Equal(resetAt) {
		t.Fatalf("fixture: kind=%v reset=%v ok=%t, want a quota failure resetting at %v", llm.Kind(err), got, ok, resetAt)
	}
	return err
}

// quotaResetAt is the reset every test's usage limit names: two hours after
// the fake clock's start.
var quotaResetAt = time.Unix(1000, 0).Add(2 * time.Hour)

// recoverProvider makes the adapter answer every later request with a
// communicate call, the provider's quota having come back.
func recoverProvider(adapter *streamingAdapter) {
	var calls atomic.Int64
	adapter.mu.Lock()
	adapter.streamErr = nil
	adapter.streamScript = func(st *llm.ChanStream) {
		call := communicateCall("recovered-"+strconv.FormatInt(calls.Add(1), 10), "back at work")
		sendCommunicatePreview(st, call)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}
	adapter.mu.Unlock()
}

// limitAfterFirstAnswer makes the adapter answer the next request with a
// communicate call and meet limit on every request after it.
func limitAfterFirstAnswer(adapter *streamingAdapter, limit error) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.streamScript = func(st *llm.ChanStream) {
		call := communicateCall("first-answer", "done with the work")
		sendCommunicatePreview(st, call)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
		adapter.mu.Lock()
		adapter.streamErr = limit
		adapter.mu.Unlock()
	}
}

func streamCalls(adapter *streamingAdapter) int {
	_, n := adapter.Counts()
	return n
}

func adapterRequests(adapter *streamingAdapter) []llm.Request {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return append([]llm.Request(nil), adapter.requests...)
}

// inputRun is one ProcessInputKind call running in the background, the way
// the serve loop runs an input while the session's clients keep talking to it.
type inputRun struct {
	done chan struct{}
	out  string
	err  error
}

func startInput(ctx context.Context, s *Session, input string, kind EntryKind, images ...ImageAttachment) *inputRun {
	run := &inputRun{done: make(chan struct{})}
	go func() {
		defer close(run.done)
		run.out, run.err = s.ProcessInputKind(ctx, input, images, kind)
	}()
	return run
}

func (r *inputRun) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// awaitQuotaWait waits until the input's model call is waiting out the usage
// limit, failing if the input ends first.
func (r *inputRun) awaitQuotaWait(t *testing.T, s *Session) {
	t.Helper()
	testwait.Until(t, "the model call waits for quota", func() bool {
		if r.finished() {
			t.Fatalf("the input ended (out %q, err %v) instead of waiting for the usage limit to reset", r.out, r.err)
		}
		return s.waitingForQuota()
	})
}

// awaitEnd waits for the input to return.
func (r *inputRun) awaitEnd(t *testing.T, tripped <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-r.done:
	case <-tripped:
		t.Fatalf("the input never ended: %s", what)
	}
}

// reachReset moves the fake clock to the usage limit's reset.
func reachReset(clk *agenttest.FakeClock) {
	clk.Advance(2 * time.Hour)
	clk.Drain()
}

// A usage-limit 429 that names its reset time means every request before
// then fails the same way. The model call waits inside itself instead of
// failing the turn: no further requests, the session stays busy (so it does
// not retire), notifications arriving meanwhile queue as they do behind any
// running turn, and an active goal stays active. At the reset the call
// retries and the turn finishes; the queued notification is then delivered
// once.
func TestUsageLimitWaitsInsideTheModelCall(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	if _, err := s.SetGoal(context.Background(), "ship the release"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	s.SetKickFunc(func(string) {})
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	enqueueCompletedJobNotification(t, s, "job_quota")
	s.notify()
	armOneRootAttention(t, s, "dlg_quota", "delegate:dlg_quota/delivery/1")
	clk.Advance(time.Hour)
	clk.Drain()
	if got := streamCalls(adapter); got != 1 {
		t.Fatalf("model requests before the reset = %d, want only the one that met the limit", got)
	}
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState while waiting = %q, want the session busy in its turn", got)
	}
	if !slices.ContainsFunc(s.retirementInputBlockers(), func(b RetirementBlocker) bool { return b.Category == "turn" }) {
		t.Fatal("a session waiting for quota inside its turn is not blocked from retiring by that turn")
	}
	if status, _, _ := s.GoalStatus(); status != string(goal.StatusActive) {
		t.Fatalf("goal status while waiting = %q, want it still active", status)
	}

	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
	if run.err != nil {
		t.Fatalf("the input after the reset: %v", run.err)
	}
	if s.waitingForQuota() {
		t.Fatal("the session still waits for quota after its call resumed")
	}
	// The scripted provider never makes progress, so the goal runs its
	// continuations until the no-progress breaker stops it: it was driven on
	// after the wait, not blocked by the usage limit.
	if snap, _ := s.getOrCreateGoalStore().Snapshot(); snap.Iterations == 0 {
		t.Fatalf("goal after the wait = %+v, want its continuations to have run", snap)
	}
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if got := s.jobNotificationsDelivered(); got != 1 {
		t.Fatalf("job notifications delivered = %d, want the one queued during the wait delivered once", got)
	}
	if !requestsContain(adapterRequests(adapter)[1:], "job_quota") {
		t.Fatal("no request after the reset carried the job completion queued during the wait")
	}
}

// The wait is session state a client reads while the session is busy: the
// failure summary names the usage limit and when the call resumes, and it
// clears once the call resumes.
func TestWaitingForQuotaIsVisibleInSessionState(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	trip := tripwireCtx(t).Done()
	if failure := s.RestingFailure(); failure != nil {
		t.Fatalf("precondition: failure before any turn = %+v", failure)
	}
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	failure := s.RestingFailure()
	if failure == nil || failure.ResumesAt != quotaResetAt.UnixMilli() {
		t.Fatalf("failure while waiting = %+v, want it to resume at %d", failure, quotaResetAt.UnixMilli())
	}
	if failure.Cause == nil || failure.Cause.Status != 429 || failure.Cause.Provider != "openai" {
		t.Fatalf("failure cause while waiting = %+v, want the provider's 429", failure.Cause)
	}

	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
	if failure := s.RestingFailure(); failure != nil {
		t.Fatalf("failure after the call resumed = %+v, want none", failure)
	}
}

// A model switch while waiting is the user choosing a model the spent quota
// may not limit: the work moves to it at once, without waiting for the
// reset, recording the switch before the new model's answer.
func TestModelSwitchWhileWaitingForQuotaRetriesOnTheNewModel(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	recoverProvider(adapter)
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	run.awaitEnd(t, trip, "the switch resumes the call")
	if run.err != nil {
		t.Fatalf("the input after the switch: %v", run.err)
	}
	reqs := adapterRequests(adapter)
	if len(reqs) != 2 || reqs[1].Model != "gpt-5.4" {
		models := make([]string, 0, len(reqs))
		for _, req := range reqs {
			models = append(models, req.Model)
		}
		t.Fatalf("requests ran on %v, want the limited one then one retry on gpt-5.4", models)
	}
	if len(reqs[0].Messages) == 0 || reqs[0].Messages[0].Role != llm.RoleSystem ||
		len(reqs[1].Messages) == 0 || reqs[1].Messages[0].Role != llm.RoleSystem {
		t.Fatalf("expected system message at index 0 in both requests: req0=%+v req1=%+v", reqs[0].Messages, reqs[1].Messages)
	}
	if reqs[1].Messages[0].Text() != reqs[0].Messages[0].Text() {
		t.Fatalf("model switch during quota wait mutated launch SystemPrompt:\nfirst:\n%s\nretry:\n%s", reqs[0].Messages[0].Text(), reqs[1].Messages[0].Text())
	}
	if !slices.ContainsFunc(reqs[1].Messages, func(m llm.Message) bool {
		txt := m.Text()
		return strings.Contains(txt, "<environment_context>") && strings.Contains(txt, "model: gpt-5.4")
	}) {
		t.Fatalf("retry request to new model missing <environment_context> with model: gpt-5.4; messages=%+v", reqs[1].Messages)
	}
	// The switch is recorded inside the turn, before the answer the new
	// model gave.
	s.mu.Lock()
	switchAt, answerAt := -1, -1
	for i, turn := range s.history {
		switch turn.Kind {
		case schema.TurnModelSwitch:
			if turn.ModelSwitch != nil && turn.ModelSwitch.NewModel == "gpt-5.4" {
				switchAt = i
			}
		case schema.TurnAssistant:
			answerAt = i
		}
	}
	s.mu.Unlock()
	if switchAt < 0 || answerAt < switchAt {
		t.Fatalf("history has the switch at %d and the last answer at %d, want the switch recorded before the new model's answer", switchAt, answerAt)
	}
}

func TestModelSwitchWhileWaitingForGoalContinuationQuotaKeepsGoalPromptLast(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	trip := tripwireCtx(t).Done()
	const goalPrompt = "GOAL_QUOTA_CONTINUATION_MARKER_4e7b"
	run := startInput(context.Background(), s, goalPrompt, EntryContinuation)
	run.awaitQuotaWait(t, s)

	recoverProvider(adapter)
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	run.awaitEnd(t, trip, "the switch resumes the goal continuation call")
	if run.err != nil {
		t.Fatalf("the continuation after the switch: %v", run.err)
	}
	reqs := adapterRequests(adapter)
	if len(reqs) != 2 || reqs[1].Model != "gpt-5.4" {
		t.Fatalf("requests = %d (retry model=%q), want 2 with retry on gpt-5.4", len(reqs), reqs[len(reqs)-1].Model)
	}
	msgs := reqs[1].Messages
	if len(msgs) < 2 || !strings.Contains(msgs[len(msgs)-1].Text(), goalPrompt) || strings.Contains(msgs[len(msgs)-1].Text(), "<environment_context>") {
		t.Fatalf("retry Messages[len-1] displaced driving goal prompt:\n%s", msgs[len(msgs)-1].Text())
	}
	envIdx, goalIdx := -1, -1
	for i, m := range msgs {
		txt := m.Text()
		if strings.Contains(txt, "<environment_context>") && strings.Contains(txt, "model: gpt-5.4") {
			envIdx = i
		}
		if strings.Contains(txt, goalPrompt) {
			goalIdx = i
		}
	}
	if envIdx < 0 || goalIdx < 0 || envIdx >= goalIdx {
		t.Fatalf("expected <environment_context> with model: gpt-5.4 before goal prompt (envIdx=%d goalIdx=%d); messages=%+v", envIdx, goalIdx, msgs)
	}
	s.mu.Lock()
	hasModelSwitch := slices.ContainsFunc(s.history, func(tn schema.Turn) bool {
		return tn.Kind == schema.TurnModelSwitch && tn.ModelSwitch != nil && tn.ModelSwitch.NewModel == "gpt-5.4"
	})
	s.mu.Unlock()
	if !hasModelSwitch {
		t.Fatal("TurnModelSwitch marker missing from history")
	}
}

// A user message while waiting tries the provider once: the user may know
// the quota came back. A steer rides that try; if the limit still holds, the
// call keeps waiting with the steer delivered. A queued message wakes the
// same one try and runs as its own turn once the waiting one finishes.
func TestUserMessageWhileWaitingForQuotaRetriesOnce(t *testing.T) {
	type send func(t *testing.T, s *Session, text string)
	steer := func(t *testing.T, s *Session, text string) {
		t.Helper()
		if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: "steer-" + text,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatalf("steer: %v", err)
		}
	}
	queue := func(t *testing.T, s *Session, text string) {
		t.Helper()
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue-" + text,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatalf("queue: %v", err)
		}
	}
	for _, tc := range []struct {
		name string
		send send
		// carried says whether the retry's request carries the message.
		carried bool
	}{
		{"steer", steer, true},
		{"queued message", queue, false},
	} {
		t.Run(tc.name+" still limited", func(t *testing.T) {
			s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
			serveSessionWithMutationStore(t, s)
			trip := tripwireCtx(t).Done()
			run := startInput(context.Background(), s, "start the work", EntryUserInput)
			run.awaitQuotaWait(t, s)

			tc.send(t, s, "is the quota back yet")
			testwait.Until(t, "the user's message retries the call", func() bool { return streamCalls(adapter) == 2 })
			run.awaitQuotaWait(t, s)
			if tc.carried && !requestsContain(adapterRequests(adapter)[1:], "is the quota back yet") {
				t.Fatal("the retry the steer woke did not carry the steer")
			}
			clk.Advance(time.Hour)
			clk.Drain()
			if got := streamCalls(adapter); got != 2 {
				t.Fatalf("model requests after the user's one try = %d, want 2: the call kept waiting", got)
			}

			recoverProvider(adapter)
			reachReset(clk)
			run.awaitEnd(t, trip, "the call resumes at the reset")
			if run.err != nil {
				t.Fatalf("the input after the reset: %v", run.err)
			}
			if !requestsContain(adapterRequests(adapter)[2:], "is the quota back yet") {
				t.Fatal("no request after the reset carried the user's message")
			}
		})
	}
	t.Run("quota came back", func(t *testing.T) {
		s, _, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
		serveSessionWithMutationStore(t, s)
		trip := tripwireCtx(t).Done()
		run := startInput(context.Background(), s, "start the work", EntryUserInput)
		run.awaitQuotaWait(t, s)

		recoverProvider(adapter)
		steer(t, s, "try again now")
		run.awaitEnd(t, trip, "the steer resumes the call")
		if run.err != nil {
			t.Fatalf("the input after the quota came back: %v", run.err)
		}
		if got := streamCalls(adapter); got != 2 || !requestsContain(adapterRequests(adapter)[1:], "try again now") {
			t.Fatalf("model requests = %d, want the limited one then one carrying the steer", got)
		}
	})
}

// Waiting is not working: the wait and the retries it ends in do not count
// as model rounds against the input's budget.
func TestQuotaWaitDoesNotSpendRounds(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSessionWithMutationStore(t, s)
	trip := tripwireCtx(t).Done()
	s.mu.Lock()
	roundsBefore := s.totalRounds
	s.mu.Unlock()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-rounds",
		Input:            []appwire.InputItem{{Type: "text", Text: "still there?"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	testwait.Until(t, "the steer retries the call", func() bool { return streamCalls(adapter) == 2 })
	run.awaitQuotaWait(t, s)
	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
	s.mu.Lock()
	rounds := s.totalRounds - roundsBefore
	s.mu.Unlock()
	if rounds != 1 {
		t.Fatalf("model rounds spent = %d over three requests, want 1: the waits counted as rounds", rounds)
	}
}

// A Stop while waiting is an ordinary interrupt: the call stops waiting at
// once, the turn ends as cancelled rather than failed, and the goal stays
// active as it does after any Stop.
func TestStopWhileWaitingForQuotaIsAnOrdinaryInterrupt(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	if _, err := s.SetGoal(context.Background(), "ship the release"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	s.SetKickFunc(func(string) {})
	trip := tripwireCtx(t).Done()
	// The turn context a user's Stop cancels, marked as production marks it.
	turnCtx, stop := context.WithCancel(context.Background())
	defer stop()
	run := startInput(WithQueuedInputDrainOnInterrupt(turnCtx, context.Background()), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	stop()
	run.awaitEnd(t, trip, "the Stop ends the wait")
	if !errors.Is(run.err, context.Canceled) {
		t.Fatalf("input error after the Stop = %v, want the ordinary cancellation", run.err)
	}
	if s.waitingForQuota() {
		t.Fatal("the session still waits for quota after the Stop")
	}
	if got := s.WireState(); got == appwire.ThreadStatusSystemError {
		t.Fatal("a stopped wait reads Failed")
	}
	if status, _, _ := s.GoalStatus(); status != string(goal.StatusActive) {
		t.Fatalf("goal status after the Stop = %q, want it active as after any Stop", status)
	}
	if got := streamCalls(adapter); got != 1 {
		t.Fatalf("model requests = %d, want only the one that met the limit", got)
	}
}

// A one-shot run (`evener run`, and every delegate under it) has no human to
// switch models and exits when its work drains, so a wait until the reset
// could hold the process for days. Its turn fails fast with the usage limit,
// as any provider failure fails it.
func TestOneShotRunFailsFastOnUsageLimit(t *testing.T) {
	dir := t.TempDir()
	adapter := &streamingAdapter{name: "openai", streamErr: usageLimitError(t, "openai", quotaResetAt)}
	c := llm.NewClient()
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	s := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:        dir,
		LLMRetryPolicy:  &policy,
		clock:           agenttest.NewFakeClock(),
		TurnEndsProcess: true,
	}))
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitEnd(t, trip, "a one-shot turn fails on the usage limit")
	if llm.Kind(run.err) != llm.KindQuotaExceeded {
		t.Fatalf("one-shot input error = %v, want the usage-limit failure", run.err)
	}
	if got := streamCalls(adapter); got != 1 {
		t.Fatalf("model requests = %d, want one", got)
	}
}

// A usage limit that names no reset time keeps today's handling: the call
// does not wait, the turn fails, and the goal blocks as on any provider
// failure.
func TestUsageLimitWithoutResetTimeDoesNotWait(t *testing.T) {
	body := map[string]any{"error": map[string]any{"type": "usage_limit_reached", "message": "The usage limit has been reached"}}
	err := llm.ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", body, nil)
	if _, ok := llm.UsageLimitResetAt(err); ok || llm.Kind(err) != llm.KindQuotaExceeded {
		t.Fatalf("fixture: want a quota failure with no reset time, got kind %v", llm.Kind(err))
	}
	s, _, _, _ := newAttentionLivelockSession(t, err)
	serveSession(t, s)
	if _, setErr := s.SetGoal(context.Background(), "ship the release"); setErr != nil {
		t.Fatalf("SetGoal: %v", setErr)
	}
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitEnd(t, trip, "a usage limit without a reset time fails the turn")
	if llm.Kind(run.err) != llm.KindQuotaExceeded {
		t.Fatalf("input error = %v, want the usage-limit failure", run.err)
	}
	if status, _, _ := s.GoalStatus(); status != string(goal.StatusBlocked) {
		t.Fatalf("goal status = %q, want blocked as on any provider failure", status)
	}
}

// newQuotaDelegateRoot is a root session that can run real delegates, every
// one of them on adapter and the fake clock.
func newQuotaDelegateRoot(t *testing.T, adapter llm.ProviderAdapter) (*Session, *agenttest.FakeClock) {
	t.Helper()
	return newQuotaDelegateRootWith(t, adapter, func(*SessionConfig) {})
}

// newQuotaDelegateRootWith is newQuotaDelegateRoot with configure applied to
// the root's config.
func newQuotaDelegateRootWith(t *testing.T, adapter llm.ProviderAdapter, configure func(*SessionConfig)) (*Session, *agenttest.FakeClock) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	cfg := SessionConfig{
		StateDir:         dir,
		LLMRetryPolicy:   &policy,
		MaxSubagentDepth: 2,
		clock:            clk,
	}
	configure(&cfg)
	s := newSession(t, withClient(c), withDir(dir), withConfig(cfg))
	return s, clk
}

// startQuotaDelegate creates a delegate under root and returns its runtime.
func startQuotaDelegate(t *testing.T, root *Session) (*subagent, string) {
	t.Helper()
	created := root.createDelegate(context.Background(), delegateArgs{Task: "do the delegated work"})
	if created.Err != nil {
		t.Fatalf("createDelegate: %v", created.Err)
	}
	sub := root.subagents.get(created.ChildSessionID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %q has no runtime", created.ChildSessionID)
	}
	return sub, created.DelegateID
}

func subagentDone(sub *subagent) bool {
	select {
	case <-sub.done:
		return true
	default:
		return false
	}
}

// A delegate's generation turn meeting the limit waits in its call like any
// other: the run stays open and running (the parent sees it working, not
// failed), and it resumes at the reset and finishes its work.
func TestDelegateGenerationWaitsForQuota(t *testing.T) {
	adapter := &streamingAdapter{name: "openai", streamErr: usageLimitError(t, "openai", quotaResetAt)}
	root, clk := newQuotaDelegateRoot(t, adapter)
	sub, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's call waits for quota", func() bool {
		if subagentDone(sub) {
			t.Fatalf("the delegate's run ended on the usage limit: status=%q err=%v", sub.status, sub.err)
		}
		return sub.sess.waitingForQuota()
	})
	sub.mu.Lock()
	status := sub.status
	sub.mu.Unlock()
	if status != SubagentRunning {
		t.Fatalf("delegate status while waiting = %q, want running", status)
	}

	recoverProvider(adapter)
	reachReset(clk)
	testwait.Until(t, "the delegate's run finishes after the reset", func() bool { return subagentDone(sub) })
	sub.mu.Lock()
	status, runErr, fatal := sub.status, sub.err, sub.fatalRunGated
	sub.mu.Unlock()
	if status == SubagentFailed || runErr != nil || fatal {
		t.Fatalf("delegate after the reset: status=%q err=%v fatal-gated=%t, want it finished", status, runErr, fatal)
	}
	if got := streamCalls(adapter); got != 2 {
		t.Fatalf("model requests = %d, want the limited one and one after the reset", got)
	}
}

// Stopping a delegate that waits for quota is an ordinary Stop: the run
// ends cancelled rather than on the usage limit, and the fatal gate that would stop the work
// its subtree owns stays shut, so a job the delegate started survives.
func TestStoppingAQuotaWaitingDelegateIsAnOrdinaryStop(t *testing.T) {
	adapter := &streamingAdapter{name: "openai", streamErr: usageLimitError(t, "openai", quotaResetAt)}
	root, _ := newQuotaDelegateRoot(t, adapter)
	sub, delegateID := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's call waits for quota", func() bool {
		if subagentDone(sub) {
			t.Fatalf("the delegate's run ended on the usage limit: status=%q err=%v", sub.status, sub.err)
		}
		return sub.sess.waitingForQuota()
	})
	jm := sub.sess.jobManager
	running := &jobstore.JobRecord{JobID: "job_descendant", Type: jobstore.JobShell, Status: jobstore.StatusRunning, Background: true, OwnerSessionID: sub.sess.ID()}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: running})
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(running.JobID)
		jm.mu.Unlock()
	})

	if _, err := jobStopTool(context.Background(), root, map[string]any{"job_id": delegateID}, jobToolResultDefaultMaxChar); err != nil {
		t.Fatalf("job_stop: %v", err)
	}
	testwait.Until(t, "the stopped delegate's run ends", func() bool { return subagentDone(sub) })
	sub.mu.Lock()
	runErr, fatal := sub.err, sub.fatalRunGated
	sub.mu.Unlock()
	if !errors.Is(runErr, context.Canceled) || fatal || delegateFatalRun(runErr) {
		t.Fatalf("stopped quota-waiting delegate: fatal-gated=%t err=%v, want a nonfatal cancellation", fatal, runErr)
	}
	survivedRun, _, _ := jm.recordForRead(running.JobID)
	survived := survivedRun != nil
	if !survived {
		t.Fatal("stopping the waiting delegate stopped a job it owned, as a fatal run would")
	}
	if got := streamCalls(adapter); got != 1 {
		t.Fatalf("model requests = %d, want only the one that met the limit", got)
	}
}

// A delegate can first meet the limit after its own turn succeeded: in a
// finalization drain's notification turn, which runs while a job it owns
// still runs. That turn waits in its call like any other, and the run then
// finishes without failing, with the completion delivered once.
func TestDelegateFinalizationTurnWaitsForQuota(t *testing.T) {
	limit := usageLimitError(t, "openai", quotaResetAt)
	s, clk, _, adapter := newAttentionLivelockSession(t, nil)
	limitAfterFirstAnswer(adapter, limit)
	// A job the delegate owns runs past its turn, holding the drain open.
	jm := s.jobManager
	running := &jobstore.JobRecord{JobID: "job_owned", Type: jobstore.JobShell, Status: jobstore.StatusRunning, Background: true, OwnerSessionID: s.ID()}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: running})
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(running.JobID)
		jm.mu.Unlock()
	})

	// The sub drives sub.run directly on its own session, as the cancel tests
	// in subagents_test.go do.
	sub := &subagent{id: s.id, sess: s, running: true, status: SubagentRunning, done: make(chan struct{})}
	finished := make(chan struct{})
	go func() {
		sub.run(context.Background(), "do the delegated work", nil)
		close(finished)
	}()
	trip := tripwireCtx(t).Done()
	testwait.Until(t, "the delegate's finalization drain", func() bool {
		sub.mu.Lock()
		defer sub.mu.Unlock()
		return sub.finalizing
	})

	// The job finishes; its completion's notification turn meets the limit.
	// Enqueue the completion before the job leaves the run registry, the order
	// armFinalizedJob uses: a drain pass that lands between the two must see
	// the pending notification, never neither signal.
	enqueueCompletedJobNotification(t, s, "job_owned_done")
	jm.mu.Lock()
	jm.runs.Remove(running.JobID)
	jm.mu.Unlock()
	s.notify()
	testwait.Until(t, "the finalization turn waits for quota", func() bool {
		select {
		case <-finished:
			t.Fatalf("the delegate's run ended (status=%q err=%v) when its finalization turn met the usage limit", sub.status, sub.err)
		default:
		}
		return s.waitingForQuota()
	})

	limited := streamCalls(adapter)
	recoverProvider(adapter)
	reachReset(clk)
	select {
	case <-finished:
	case <-trip:
		t.Fatal("the delegate's run did not finish after the reset")
	}
	sub.mu.Lock()
	status, fatal := sub.status, sub.fatalRunGated
	sub.mu.Unlock()
	if status == SubagentFailed || fatal {
		t.Fatalf("delegate after the reset: status=%q fatal-gated=%t, want it finished without failing", status, fatal)
	}
	if got := s.jobNotificationsDelivered(); got != 1 {
		t.Fatalf("job notifications delivered = %d, want the completion delivered once", got)
	}
	if !requestsContain(adapterRequests(adapter)[limited:], "job_owned_done") {
		t.Fatal("no request after the reset carried the completion")
	}
}

// An idle delegate's notification turn, driven by its parent, waits in its
// call too. The drive's hung-turn bound does not cut a waiting turn loose:
// that would fail the delegate fatally on a limit that clears by itself. At
// the reset the turn delivers the notification and the drive ends.
func TestIdleDelegateNotificationDriveWaitsForQuota(t *testing.T) {
	adapter := &streamingAdapter{name: "openai"}
	limitAfterFirstAnswer(adapter, usageLimitError(t, "openai", quotaResetAt))
	root, clk := newQuotaDelegateRoot(t, adapter)
	sub, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's first run finishes", func() bool { return subagentDone(sub) })
	enqueueCompletedJobNotification(t, sub.sess, "job_idle_child")

	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the notification drive did not launch")
	}
	testwait.Until(t, "the drive turn waits for quota", sub.sess.waitingForQuota)
	// Several hung-turn bounds pass on the session clock while the turn waits.
	for range 3 {
		clk.Advance(driveTurnTimeout)
		clk.Drain()
	}
	if !sub.sess.waitingForQuota() || !driving(sub) {
		t.Fatalf("after the drive's bound: waiting=%t driving=%t, want the drive turn still waiting", sub.sess.waitingForQuota(), driving(sub))
	}
	// The root answers the waiting delegate's usage limit for its list row.
	if wait := root.DescendantQuotaWaits([]string{sub.sess.ID()})[sub.sess.ID()]; wait == nil || wait.ResumesAt != quotaResetAt.UnixMilli() {
		t.Fatalf("the root's answer for the waiting delegate = %+v, want it resuming at %d", wait, quotaResetAt.UnixMilli())
	}

	recoverProvider(adapter)
	reachReset(clk)
	testwait.Until(t, "the drive ends after the reset", func() bool { return !driving(sub) })
	sub.mu.Lock()
	fatal := sub.fatalRunGated
	sub.mu.Unlock()
	if fatal {
		t.Fatal("the drive turn that waited for quota gated the delegate as fatally failed")
	}
	if got := sub.sess.jobNotificationsDelivered(); got != 1 {
		t.Fatalf("job notifications delivered = %d, want the one the drive carried", got)
	}
}

// The root's own notification turn — here carrying a delegate's report —
// waits in its call the same way, and the report is delivered once at the
// reset.
func TestRootNotificationTurnWaitsForQuota(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	trip := tripwireCtx(t).Done()
	armOneRootAttention(t, s, "dlg_report", "delegate:dlg_report/delivery/1")
	run := startInput(context.Background(), s, "", EntryNotification)
	run.awaitQuotaWait(t, s)
	if !slices.ContainsFunc(s.retirementInputBlockers(), func(b RetirementBlocker) bool { return b.Category == "turn" }) {
		t.Fatal("a notification turn waiting for quota does not hold the session from retiring")
	}

	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the notification turn resumes at the reset")
	if run.err != nil {
		t.Fatalf("the notification turn after the reset: %v", run.err)
	}
	reqs := adapterRequests(adapter)
	if len(reqs) != 2 || !requestsContain(reqs[1:], "dlg_report") {
		t.Fatalf("requests = %d, want the limited one and one retry carrying the report", len(reqs))
	}
	if s.pendingRootDelegateAttention() {
		t.Fatal("the delegate report is still pending after the turn that carried it")
	}
}

// limitedForAdapter meets a usage limit on every request that carries
// marker, while limited is set, and answers every other request as adapter
// does: one account exhausted, the rest of the tree healthy.
type limitedForAdapter struct {
	*streamingAdapter
	marker  string
	limit   error
	limited atomic.Bool
	refused atomic.Int64
}

func (a *limitedForAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if a.limited.Load() && requestsContain([]llm.Request{req}, a.marker) {
		a.refused.Add(1)
		return nil, a.limit
	}
	return a.streamingAdapter.Stream(ctx, req)
}

// A drive turn waiting out a usage limit gives its drive-budget slot back
// for the wait: waits can last days, and a child on a healthy model must not
// queue behind them. With the drive budget full of a waiting drive, a drive
// for a healthy child still runs; the waiting drive takes a slot again to
// retry once the reset comes.
func TestWaitingDriveGivesBackItsDriveSlot(t *testing.T) {
	base := &streamingAdapter{name: "openai"}
	recoverProvider(base)
	adapter := &limitedForAdapter{streamingAdapter: base, marker: "job_on_limited_account", limit: usageLimitError(t, "openai", quotaResetAt)}
	adapter.limited.Store(true)
	root, clk := newQuotaDelegateRoot(t, adapter)
	root.driveCounter = supervision.NewTreeCounter(1)
	root.mu.Lock()
	root.cfg.spawn.driveCounter = root.driveCounter
	root.mu.Unlock()
	limited, _ := startQuotaDelegate(t, root)
	healthy, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "both delegates finish their first runs", func() bool { return subagentDone(limited) && subagentDone(healthy) })

	enqueueCompletedJobNotification(t, limited.sess, "job_on_limited_account")
	if !root.driveSubagentNotificationTurn(limited) {
		t.Fatal("the limited child's drive did not launch")
	}
	testwait.Until(t, "the limited child's drive waits for quota", limited.sess.waitingForQuota)
	enqueueCompletedJobNotification(t, healthy.sess, "job_on_healthy_account")
	if !root.driveSubagentNotificationTurn(healthy) {
		t.Fatal("a healthy child's drive could not launch: the waiting drive kept the only drive slot")
	}
	testwait.Until(t, "the healthy child's drive delivers", func() bool { return healthy.sess.jobNotificationsDelivered() == 1 })
	testwait.Until(t, "the healthy drive ends", func() bool { return !driving(healthy) })
	if !limited.sess.waitingForQuota() {
		t.Fatal("the limited child stopped waiting while its limit holds")
	}

	adapter.limited.Store(false)
	reachReset(clk)
	testwait.Until(t, "the limited child's drive delivers after the reset", func() bool { return limited.sess.jobNotificationsDelivered() == 1 })
	testwait.Until(t, "the limited drive ends", func() bool { return !driving(limited) })
	if got := adapter.refused.Load(); got != 1 {
		t.Fatalf("requests against the limit = %d, want only the one that began the wait", got)
	}
}

// A goal the user clears while a call waits does not come back when the
// call resumes: the turn finishes, and nothing continues the goal.
func TestQuotaWaitDoesNotResumeAClearedGoal(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	if _, err := s.SetGoal(context.Background(), "ship the release"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	var kicks atomic.Int64
	s.SetKickFunc(func(string) { kicks.Add(1) })
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	if err := s.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
	if run.err != nil {
		t.Fatalf("the input after the reset: %v", run.err)
	}
	if status, iterations, _ := s.GoalStatus(); status == string(goal.StatusActive) || iterations != 0 {
		t.Fatalf("goal after the wait = %q with %d continuations, want the cleared goal left alone", status, iterations)
	}
	if got := kicks.Load(); got != 0 {
		t.Fatalf("goal kicks after the wait = %d, want none for a cleared goal", got)
	}
}

// A notification arriving while a notification turn's call waits joins the
// call's next try, and only that one: a wake that meets the limit again and
// the retry at the reset carry it once between them, and it is delivered
// once.
func TestNotificationArrivingDuringAWaitIsDeliveredOnce(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSessionWithMutationStore(t, s)
	trip := tripwireCtx(t).Done()
	enqueueCompletedJobNotification(t, s, "job_before_wait")
	run := startInput(context.Background(), s, "", EntryNotification)
	run.awaitQuotaWait(t, s)

	enqueueCompletedJobNotification(t, s, "job_during_wait")
	s.notify()
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-during-wait",
		Input:            []appwire.InputItem{{Type: "text", Text: "anything yet?"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	testwait.Until(t, "the steer retries the call", func() bool { return streamCalls(adapter) == 2 })
	run.awaitQuotaWait(t, s)
	if !requestsContain(adapterRequests(adapter)[1:2], "job_during_wait") {
		t.Fatal("the retry after the notification arrived did not carry it")
	}

	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
	if run.err != nil {
		t.Fatalf("the notification turn after the reset: %v", run.err)
	}
	if got := s.jobNotificationsDelivered(); got != 2 {
		t.Fatalf("job notifications delivered = %d, want each of the two delivered once", got)
	}
	reqs := adapterRequests(adapter)
	mentions := func(req llm.Request) int {
		n := 0
		for _, m := range req.Messages {
			n += strings.Count(m.Text(), "job_during_wait")
		}
		return n
	}
	// The reminder is in the transcript once: the request at the reset
	// mentions it exactly as often as the retry that first carried it.
	if carried, again := mentions(reqs[1]), mentions(reqs[2]); carried == 0 || again != carried {
		t.Fatalf("mentions of the notification that arrived during the wait: %d in the retry, %d at the reset; want it injected once", carried, again)
	}
}

// Turning queued messages into steering while a call waits ("Steer now", or
// draining the queue as steer) is the user speaking again: the call tries
// once more, carrying the steer, instead of leaving it until the reset.
func TestSteeringQueuedMessagesWhileWaitingRetriesOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steer func(t *testing.T, s *Session)
	}{
		{"drain as steer", func(t *testing.T, s *Session) {
			t.Helper()
			if _, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID: "drain-during-wait", ExpectedQueueRevision: s.clientMutations.Snapshot().QueueRevision,
			}); err != nil {
				t.Fatalf("drain as steer: %v", err)
			}
		}},
		{"promote as steer", func(t *testing.T, s *Session) {
			t.Helper()
			if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
				ClientMutationID: "promote-during-wait", Index: 0,
			}); err != nil {
				t.Fatalf("promote as steer: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
			serveSessionWithMutationStore(t, s)
			trip := tripwireCtx(t).Done()
			run := startInput(context.Background(), s, "start the work", EntryUserInput)
			run.awaitQuotaWait(t, s)
			if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
				ClientMutationID: "queued-during-wait",
				Input:            []appwire.InputItem{{Type: "text", Text: "use the other branch"}},
			}); err != nil {
				t.Fatalf("queue: %v", err)
			}
			testwait.Until(t, "the queued message retries the call", func() bool { return streamCalls(adapter) == 2 })
			run.awaitQuotaWait(t, s)

			tc.steer(t, s)
			testwait.Until(t, "the steer retries the call", func() bool { return streamCalls(adapter) == 3 })
			run.awaitQuotaWait(t, s)
			if !requestsContain(adapterRequests(adapter)[2:], "use the other branch") {
				t.Fatal("the retry the steer woke did not carry it")
			}
			recoverProvider(adapter)
			reachReset(clk)
			run.awaitEnd(t, trip, "the call resumes at the reset")
		})
	}
}

// waitingDrive is a root whose idle delegate's notification drive waits
// for quota on a fake clock, with a job the delegate owns still running.
func waitingDrive(t *testing.T, adapter *streamingAdapter) (*Session, *agenttest.FakeClock, *subagent, string, *jobstore.JobRecord) {
	t.Helper()
	root, clk := newQuotaDelegateRoot(t, adapter)
	sub, delegateID := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's first run finishes", func() bool { return subagentDone(sub) })
	jm := sub.sess.jobManager
	owned := &jobstore.JobRecord{JobID: "job_owned_by_driven", Type: jobstore.JobShell, Status: jobstore.StatusRunning, Background: true, OwnerSessionID: sub.sess.ID()}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: owned})
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(owned.JobID)
		jm.mu.Unlock()
	})
	enqueueCompletedJobNotification(t, sub.sess, "job_for_drive")
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the notification drive did not launch")
	}
	testwait.Until(t, "the drive turn waits for quota", sub.sess.waitingForQuota)
	return root, clk, sub, delegateID, owned
}

func driving(sub *subagent) bool {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.driving
}

// Stopping a delegate whose parent-driven notification turn waits for quota
// stops that turn at once, as Stop does for a running delegate: the turn
// ends as a cancellation, not a fatal failure, and the work the delegate owns
// survives. Both the user's Stop and a subtree stop reach it.
func TestStoppingADelegateWhoseDriveWaitsForQuota(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, root *Session, delegateID string)
	}{
		{"user stop", func(t *testing.T, root *Session, delegateID string) {
			t.Helper()
			outcome, err := root.StopDelegateRun(delegateID)
			if err != nil || outcome != appwire.DelegateStopStopping {
				t.Fatalf("StopDelegateRun = %q, %v; want it stopping the waiting drive", outcome, err)
			}
		}},
		{"subtree stop", func(t *testing.T, root *Session, delegateID string) {
			t.Helper()
			if _, err := jobStopTool(context.Background(), root, map[string]any{"job_id": delegateID}, jobToolResultDefaultMaxChar); err != nil {
				t.Fatalf("job_stop: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &streamingAdapter{name: "openai"}
			limitAfterFirstAnswer(adapter, usageLimitError(t, "openai", quotaResetAt))
			root, _, sub, delegateID, owned := waitingDrive(t, adapter)

			tc.stop(t, root, delegateID)
			testwait.Until(t, "the stopped drive ends", func() bool { return !driving(sub) && !sub.sess.waitingForQuota() })
			sub.mu.Lock()
			fatal := sub.fatalRunGated
			sub.mu.Unlock()
			if fatal {
				t.Fatal("stopping the waiting drive gated the delegate as fatally failed")
			}
			jm := sub.sess.jobManager
			survivedRun, _, _ := jm.recordForRead(owned.JobID)
			survived := survivedRun != nil
			if !survived {
				t.Fatal("stopping the waiting drive stopped the work the delegate owns")
			}
		})
	}
}

// The drive's hung-turn bound measures the turn's work, not its wait: once
// a wait ends, the turn gets the whole bound again. A turn that waited four
// minutes and then needs two more to answer is not cut loose a minute after
// it resumed.
func TestDriveHungTurnBoundStartsOverWhenAWaitEnds(t *testing.T) {
	adapter := &streamingAdapter{name: "openai"}
	limitAfterFirstAnswer(adapter, usageLimitError(t, "openai", quotaResetAt))
	_, clk, sub, _, _ := waitingDrive(t, adapter)
	trip := tripwireCtx(t).Done()
	clk.Advance(4 * time.Minute)
	clk.Drain()

	// The provider answers the retry only once the test lets it.
	answering := make(chan struct{})
	answer := make(chan struct{})
	adapter.mu.Lock()
	adapter.streamErr = nil
	adapter.streamScript = func(st *llm.ChanStream) {
		close(answering)
		<-answer
		call := communicateCall("after-switch", "back at work")
		sendCommunicatePreview(st, call)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}
	adapter.mu.Unlock()
	if err := sub.sess.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	select {
	case <-answering:
	case <-trip:
		t.Fatal("the switch did not retry the call")
	}
	clk.Advance(2 * time.Minute)
	clk.Drain()
	close(answer)
	testwait.Until(t, "the drive ends", func() bool { return !driving(sub) })
	sub.mu.Lock()
	fatal := sub.fatalRunGated
	sub.mu.Unlock()
	if fatal {
		t.Fatal("the hung-turn bound cut loose a turn that had worked two minutes since its wait")
	}
	if got := sub.sess.jobNotificationsDelivered(); got != 1 {
		t.Fatalf("job notifications delivered = %d, want the drive's one", got)
	}
}

// A steer accepted after the last steering drain began may not be in the
// request that met the limit, whenever it landed relative to that request:
// the wait that request begins retries at once to carry it, instead of
// leaving it until the reset.
func TestQuotaWaitRetriesAtOnceForASteerNoDrainCovered(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, nil)
	limit := usageLimitError(t, "openai", quotaResetAt)
	trip := tripwireCtx(t)
	wakes := s.quotaWakeCount()
	s.mu.Lock()
	s.inbox.NoteSteerArrival()
	s.mu.Unlock()
	retried := make(chan bool, 1)
	go func() {
		retry, err := s.waitOutUsageLimit(trip, limit, "gpt-5.6", wakes, 0)
		retried <- retry && err == nil
	}()
	select {
	case retry := <-retried:
		if !retry {
			t.Fatal("the wait ended without asking for the retry that carries the steer")
		}
	case <-trip.Done():
		t.Fatal("the wait held a steer no drain covered until the reset")
	}
	s.mu.Lock()
	drained := !s.inbox.SteerArrivedSinceDrain()
	s.mu.Unlock()
	if !drained {
		t.Fatal("the retry's steering drain did not cover the steer")
	}
}

// Retained-runtime capacity is reclaimed from finished delegates when a new
// one starts. A finished delegate whose parent-driven notification turn
// waits for quota is not quiescent: reclaiming it would tear the runtime out
// from under the waiting turn. With room for one retained runtime, starting
// another delegate leaves the waiting one alone.
func TestCapacityReclamationSparesADelegateWaitingForQuota(t *testing.T) {
	adapter := &streamingAdapter{name: "openai"}
	limitAfterFirstAnswer(adapter, usageLimitError(t, "openai", quotaResetAt))
	root, _ := newQuotaDelegateRootWith(t, adapter, func(cfg *SessionConfig) { cfg.MaxRetainedTerminal = 1 })
	waiting, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's first run finishes", func() bool { return subagentDone(waiting) })
	enqueueCompletedJobNotification(t, waiting.sess, "job_for_waiting_drive")
	if !root.driveSubagentNotificationTurn(waiting) {
		t.Fatal("the notification drive did not launch")
	}
	testwait.Until(t, "the drive turn waits for quota", waiting.sess.waitingForQuota)

	_ = root.createDelegate(context.Background(), delegateArgs{Task: "another piece of work"})
	if waiting.sess.isClosingOrClosed() || !waiting.sess.waitingForQuota() || !driving(waiting) {
		t.Fatalf("after another delegate started: closed=%t waiting=%t driving=%t, want the waiting drive's runtime left alone",
			waiting.sess.isClosingOrClosed(), waiting.sess.waitingForQuota(), driving(waiting))
	}
}

// A switch applied while a call waits mid-turn moves the rest of the turn to
// a model the earlier rounds were not produced for. Those rounds become prior
// history for it: the new target's provenance rules apply to them, so it is
// not sent the old model's signed thinking. The turn still finishes on the
// new model, a notification queued during the wait is delivered once, and an
// active goal stays active.
func TestModelSwitchWhileWaitingFiltersThisTurnsEarlierReasoning(t *testing.T) {
	limit := usageLimitError(t, "anthropic", quotaResetAt)
	progress := communicateCallArgs("progress-update", map[string]any{"content": "halfway there", "next": "send_and_continue"})
	done := communicateCall("finished", "back at work")
	steps := []func(llm.Request) (llm.Response, error){
		// The old model's first round thinks (signed) and makes progress.
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{Provider: "anthropic", Model: req.Model, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "old-model reasoning", Signature: "sig-old-model"}},
				{Kind: llm.ContentToolCall, ToolCall: &progress},
			}}, Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls}}, nil
		},
		// Its next round meets the usage limit.
		func(llm.Request) (llm.Response, error) { return llm.Response{}, limit },
	}
	// The new model answers this and every later request (the goal's
	// continuations included).
	for range 20 {
		steps = append(steps, func(req llm.Request) (llm.Response, error) {
			return llm.Response{Provider: "anthropic", Model: req.Model, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &done},
			}}, Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls}}, nil
		})
	}
	adapter := newFakeErrAdapter("anthropic", steps)
	dir := t.TempDir()
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	s := newSession(t, withAdapter(adapter), withProfile(baseProviderProfile("anthropic", "claude-opus-4-6")), withDir(dir),
		withConfig(SessionConfig{StateDir: dir, LLMRetryPolicy: &policy, clock: clk}))
	serveSession(t, s)
	if _, err := s.SetGoal(context.Background(), "ship the release"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	s.SetKickFunc(func(string) {})
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)
	enqueueCompletedJobNotification(t, s, "job_during_switch")
	s.notify()
	if status, _, _ := s.GoalStatus(); status != string(goal.StatusActive) {
		t.Fatalf("goal status while waiting = %q, want active", status)
	}

	if err := s.SetModel("", "claude-sonnet-4-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	run.awaitEnd(t, trip, "the switch resumes the call")
	if run.err != nil {
		t.Fatalf("the input after the switch: %v", run.err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want the progress round, the limited one and the retry", len(reqs))
	}
	retry := reqs[2]
	if retry.Model != "claude-sonnet-4-5" {
		t.Fatalf("the retry ran on %q, want claude-sonnet-4-5", retry.Model)
	}
	if hasContentKind(retry.Messages, llm.ContentThinking) {
		t.Fatal("the retry on the new model was sent the old model's signed thinking from this turn's earlier round")
	}
	keptRound := false
	for _, m := range retry.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.ID == "progress-update" {
				keptRound = true
			}
		}
	}
	if !keptRound {
		t.Fatal("the retry lost the earlier round's progress update itself")
	}
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if got := s.jobNotificationsDelivered(); got != 1 {
		t.Fatalf("job notifications delivered = %d, want the one queued during the wait delivered once", got)
	}
	if status, iterations, _ := s.GoalStatus(); status == string(goal.StatusBlocked) && iterations == 0 {
		t.Fatal("the goal blocked on the usage limit instead of continuing")
	}
}

// A Stop that lands while a switch picked during the wait is still being
// applied ends the turn as a Stop: the retry never runs, so nothing the
// retry would have carried is consumed. Steering waiting for the next
// request stays queued for whatever runs after the Stop.
func TestStopDuringTheSwitchAfterAWaitLeavesSteeringQueued(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	serveSession(t, s)
	turnCtx, stop := context.WithCancel(context.Background())
	defer stop()
	// The Stop lands while the switch is being applied.
	s.cfg.testOnly.beforeModelSwitchPublish = stop
	trip := tripwireCtx(t).Done()
	run := startInput(WithQueuedInputDrainOnInterrupt(turnCtx, context.Background()), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)
	if err := s.Steer("steering for the next request"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	recoverProvider(adapter)
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	run.awaitEnd(t, trip, "the Stop ends the turn")
	if !errors.Is(run.err, context.Canceled) {
		t.Fatalf("input error = %v, want the Stop's cancellation", run.err)
	}
	if got := streamCalls(adapter); got != 1 {
		t.Fatalf("model requests = %d, want only the limited one: the retry must not run after the Stop", got)
	}
	s.mu.Lock()
	queued := slices.ContainsFunc(s.inbox.SteeringSnapshot(), func(m steeringMessage) bool { return m.Text == "steering for the next request" })
	s.mu.Unlock()
	if !queued {
		t.Fatal("the Stopped turn consumed steering its retry never carried")
	}
}

// A notification drive and a retained-capacity reclamation can start at the
// same moment on one finished delegate. They must not both proceed: here the
// reclamation runs in the window after the drive marked the delegate driving
// and before its turn started, and it leaves the runtime alone, so the drive's
// turn runs and delivers.
func TestCapacityReclamationDoesNotRaceALaunchingDrive(t *testing.T) {
	adapter := &streamingAdapter{name: "openai"}
	recoverProvider(adapter)
	root, _ := newQuotaDelegateRootWith(t, adapter, func(cfg *SessionConfig) { cfg.MaxRetainedTerminal = 1 })
	driven, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's first run finishes", func() bool { return subagentDone(driven) })
	enqueueCompletedJobNotification(t, driven.sess, "job_for_racing_drive")
	var driveLaunchingOnce sync.Once
	root.cfg.testOnly.driveLaunching = func() {
		driveLaunchingOnce.Do(func() {
			_ = root.createDelegate(context.Background(), delegateArgs{Task: "another piece of work"})
		})
	}

	if !root.driveSubagentNotificationTurn(driven) {
		t.Fatal("the notification drive did not launch")
	}
	if driven.sess.isClosingOrClosed() {
		t.Fatal("a reclamation tore down the runtime a launching drive was about to run its turn on")
	}
	testwait.Until(t, "the drive delivers", func() bool { return driven.sess.jobNotificationsDelivered() == 1 && !driving(driven) })
	driven.mu.Lock()
	fatal := driven.fatalRunGated
	driven.mu.Unlock()
	if fatal {
		t.Fatal("the drive's turn failed")
	}
}

// When a steer wakes a wait before its reset, the wait is over at once:
// the retry it starts announces itself (a model retry with no delay),
// which is what makes a session list drop the quota wait from the row,
// rather than leaving it until the retry's response ends.
func TestAWaitEndingAnnouncesTheRetry(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	var mu sync.Mutex
	var retries []events.ModelRetryData
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.ModelRetryData); ok {
			mu.Lock()
			retries = append(retries, data)
			mu.Unlock()
		}
	}, func() {})
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	// The retry's response does not come until the test lets it.
	answer := make(chan struct{})
	recoverProvider(adapter)
	adapter.mu.Lock()
	respond := adapter.streamScript
	adapter.streamScript = func(st *llm.ChanStream) {
		<-answer
		respond(st)
	}
	adapter.mu.Unlock()
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-ends-wait",
		Input:            []appwire.InputItem{{Type: "text", Text: "the quota is back"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	testwait.Until(t, "the steer dispatches the retry", func() bool { return streamCalls(adapter) == 2 })
	testwait.Until(t, "the retry is announced", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(retries) == 2
	})
	mu.Lock()
	announced := retries[1]
	mu.Unlock()
	if announced.DelayMS != 0 {
		t.Fatalf("the retry after the wait announced a %d ms delay, want none", announced.DelayMS)
	}
	if failure := s.RestingFailure(); failure != nil {
		t.Fatalf("while the retry streams the session still reports the wait %+v", failure)
	}
	close(answer)
	run.awaitEnd(t, trip, "the retry finishes the turn")
}

// quotaWaitAnnouncements collects the wait's own announcements — the
// ModelRetry events a quota wait emits (its start, and the zero-delay
// retry that ends it) — through the session's one authoritative consumer.
type quotaWaitAnnouncements struct {
	mu      sync.Mutex
	retries []events.ModelRetryData
}

func (a *quotaWaitAnnouncements) consume(ev events.SessionEvent) {
	if data, ok := ev.Data.(events.ModelRetryData); ok && data.WaitStartedAt != 0 {
		a.mu.Lock()
		a.retries = append(a.retries, data)
		a.mu.Unlock()
	}
}

func (a *quotaWaitAnnouncements) snapshot() []events.ModelRetryData {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]events.ModelRetryData(nil), a.retries...)
}

// awaitLen waits until the authoritative consumer has recorded n wait
// announcements. awaitQuotaWait observes the wait state, which the session
// publishes under its lock before emitting the start event, and the lossless
// consumer drains on its own goroutine — so returning from awaitQuotaWait
// is no evidence the announcement was recorded yet, and an assertion on
// the recorded count could fail with correct production behavior. Waiting
// on the consumer's own record, not the state it follows, is the only
// ordering that cannot race.
func (a *quotaWaitAnnouncements) awaitLen(t *testing.T, n int) {
	t.Helper()
	testwait.Until(t, "the wait announcements to reach the consumer", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.retries) >= n
	})
}

// A quota wait carries a daemon-issued identity on every producer: the
// start announcement and the zero-delay retry that ends it carry the same
// stamp, the thread read's failure summary carries it too, and a second
// wait of the same turn — a steer that wakes the first and meets the limit
// again — carries a strictly greater one even though both waits began at
// the same fake-clock instant (a wall clock would collide here). The
// start announcement's ResumesAt is the same instant the read summary
// carries; the wake names none.
func TestQuotaWaitAnnouncementsCarryTheWaitIdentity(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	var announcements quotaWaitAnnouncements
	s.ConsumeEventsLossless(announcements.consume, func() {})
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)

	failure := s.RestingFailure()
	if failure == nil {
		t.Fatal("no failure summary while the call waits")
	}
	announcements.awaitLen(t, 1)
	started := announcements.snapshot()
	if len(started) != 1 {
		t.Fatalf("wait start announcements = %+v, want one", started)
	}
	if started[0].ResumesAt != failure.ResumesAt {
		t.Fatalf("start announcement resumes at %d, want the read summary's %d", started[0].ResumesAt, failure.ResumesAt)
	}
	if failure.WaitStartedAt != started[0].WaitStartedAt {
		t.Fatalf("read summary stamp %d, want the start announcement's %d", failure.WaitStartedAt, started[0].WaitStartedAt)
	}

	// A steer wakes the first wait; the provider still meets the limit, so
	// the call waits again within the same turn.
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-rewaits",
		Input:            []appwire.InputItem{{Type: "text", Text: "is the quota back"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	testwait.Until(t, "the steer retries the call", func() bool { return streamCalls(adapter) == 2 })
	run.awaitQuotaWait(t, s)

	second := s.RestingFailure()
	if second == nil || second.ResumesAt != failure.ResumesAt {
		t.Fatalf("second wait's summary = %+v, want it to resume at the same reset %d", second, failure.ResumesAt)
	}
	announcements.awaitLen(t, 3)
	got := announcements.snapshot()
	if len(got) != 3 {
		t.Fatalf("wait announcements = %+v, want the first's start and wake and the second's start", got)
	}
	// The wake for wait 1 carries wait 1's stamp: a client can tell which
	// wait the retry belongs to.
	if got[1].WaitStartedAt != started[0].WaitStartedAt {
		t.Fatalf("the wake carried stamp %d, want the wait it ended's %d", got[1].WaitStartedAt, started[0].WaitStartedAt)
	}
	if got[1].ResumesAt != 0 {
		t.Fatalf("the wake carried resumesAt %d, want none: the retry installs no deadline", got[1].ResumesAt)
	}
	// The second wait's start carries a strictly greater stamp than the
	// first's, though both began at the same wall-clock instant.
	if got[2].WaitStartedAt <= started[0].WaitStartedAt {
		t.Fatalf("the second wait's stamp %d does not compare greater than the first's %d", got[2].WaitStartedAt, started[0].WaitStartedAt)
	}
	if second.WaitStartedAt != got[2].WaitStartedAt {
		t.Fatalf("second read summary stamp %d, want the second start's %d", second.WaitStartedAt, got[2].WaitStartedAt)
	}
	if got[2].ResumesAt != failure.ResumesAt {
		t.Fatalf("second start resumes at %d, want the read summary's %d", got[2].ResumesAt, failure.ResumesAt)
	}

	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
}

// A runtime restore mints a later durable boot generation, so the next wait's
// stamp must compare greater than a wait an earlier runtime issued, and each
// stamp must be its generation's first range value: the ordering rests on the
// counter minted before each runtime serves input, not on any metadata write
// between the usage limit and the wait.
func TestQuotaWaitStampIncreasesAcrossARestore(t *testing.T) {
	s, clk, _, adapter := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	if err := s.mintBootGeneration(); err != nil {
		t.Fatalf("mintBootGeneration: %v", err)
	}
	firstGeneration, err := strconv.ParseUint(s.BootGeneration(), 10, 64)
	if err != nil {
		t.Fatalf("first boot generation: %v", err)
	}
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	run.awaitQuotaWait(t, s)
	first := s.RestingFailure()
	if first == nil || first.WaitStartedAt == 0 {
		t.Fatalf("first wait's summary = %+v, want a stamped wait", first)
	}
	if want := firstGeneration*uint64(quotaWaitRangeWidth) + 1; first.WaitStartedAt != want {
		t.Fatalf("first wait's stamp = %d, want generation %d's first range value %d", first.WaitStartedAt, firstGeneration, want)
	}
	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
	if err := s.autoSaveMeta(); err != nil {
		t.Fatalf("autoSaveMeta: %v", err)
	}
	s.Close()
	meta, err := schema.LoadSessionMeta(s.stateDir, s.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}

	// The restored runtime keeps a real clock (a fake one is test state, not
	// session state), so its usage limit must name a reset still ahead.
	limit := usageLimitError(t, "openai", time.Unix(time.Now().Unix(), 0).Add(2*time.Hour))
	restoredAdapter := &streamingAdapter{name: "openai", streamErr: limit}
	restoredClient := llm.NewClient()
	restoredClient.Register(restoredAdapter)
	restored, err := RestoreSessionFromMeta(restoredClient, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(s.stateDir), meta, s.stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	t.Cleanup(restored.Close)
	if err := restored.mintBootGeneration(); err != nil {
		t.Fatalf("mintBootGeneration after restore: %v", err)
	}
	restoredGeneration, err := strconv.ParseUint(restored.BootGeneration(), 10, 64)
	if err != nil {
		t.Fatalf("restored boot generation: %v", err)
	}
	if restoredGeneration <= firstGeneration {
		t.Fatalf("restored boot generation %d did not rise above %d", restoredGeneration, firstGeneration)
	}

	secondTrip := tripwireCtx(t).Done()
	secondRun := startInput(context.Background(), restored, "start the work again", EntryUserInput)
	secondRun.awaitQuotaWait(t, restored)
	second := restored.RestingFailure()
	if second == nil || second.WaitStartedAt == 0 {
		t.Fatalf("restored wait's summary = %+v, want a stamped wait", second)
	}
	if want := restoredGeneration*uint64(quotaWaitRangeWidth) + 1; second.WaitStartedAt != want {
		t.Fatalf("restored wait's stamp = %d, want generation %d's first range value %d", second.WaitStartedAt, restoredGeneration, want)
	}
	if second.WaitStartedAt <= first.WaitStartedAt {
		t.Fatalf("restored wait's stamp %d does not compare greater than the previous runtime's %d", second.WaitStartedAt, first.WaitStartedAt)
	}
	recoverProvider(restoredAdapter)
	if _, err := restored.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-restored",
		Input:            []appwire.InputItem{{Type: "text", Text: "is the quota back"}},
	}); err != nil {
		t.Fatalf("steer the restored wait: %v", err)
	}
	secondRun.awaitEnd(t, secondTrip, "the restored call retries after the steer")
}

// A Close that lands between the usage-limit error and the wait's publication
// still ends the turn as an ordinary cancellation. A turn that ends on one lets
// its goal resume; the provider's quota error would leave it blocked.
func TestQuotaWaitClosedBeforePublicationIsACancellation(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	limit := usageLimitError(t, "openai", quotaResetAt)
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	retry, err := s.waitOutUsageLimit(context.Background(), limit, "openai", 0, 0)
	if retry {
		t.Fatal("a closed session retried its model call")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v, want context.Canceled", err)
	}
}

// The elapsed sample is the RETRY GROUP's time, not the whole model-call
// phase's: a primary model that fails over a fallback which then hits quota
// must not bill the fallback's wait the primary's runtime. The primary here
// spends 90 seconds of session time before failing permanently; the fallback
// meets the limit the instant it runs, so its wait's sample is the
// fallback's own short elapsed — not the 90 seconds the phase spans.
func TestWaitElapsedSampleIsTheQuotaGroupsOwnNotThePhases(t *testing.T) {
	limit := usageLimitError(t, "openai", quotaResetAt)
	dir := t.TempDir()
	// The primary model's stream parks until the test lets the clock run and
	// releases it; it then fails permanently, which hands the round to the
	// fallback chain. The fallback model meets the quota limit at once.
	primaryHeld := make(chan struct{})
	releasePrimary := make(chan struct{})
	adapter := &quotaFallbackAdapter{lim: limit, primaryHeld: primaryHeld, releasePrimary: releasePrimary}
	c := llm.NewClient()
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	s := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"openai/gpt-fallback"},
		clock:          clk,
	}))
	var announcements quotaWaitAnnouncements
	s.ConsumeEventsLossless(announcements.consume, func() {})
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	select {
	case <-primaryHeld:
	case <-trip:
		t.Fatal("the primary model's call never started")
	}
	// The primary spends 90 seconds of session time before failing.
	clk.Advance(90 * time.Second)
	clk.Drain()
	close(releasePrimary)
	run.awaitQuotaWait(t, s)
	announcements.awaitLen(t, 1)

	started := announcements.snapshot()
	if len(started) != 1 {
		t.Fatalf("wait start announcements = %+v, want one", started)
	}
	if got := started[0].GroupElapsedMS; got >= 90_000 {
		t.Fatalf("wait start elapsed sample = %d ms, want the fallback group's own short elapsed: the primary's 90s must not be billed to the fallback's wait", got)
	}
	if got := started[0].Model; got != "gpt-fallback" {
		t.Fatalf("wait start announcement names model %q, want the fallback's: the limit the fallback met is not the primary's to report", got)
	}

	adapter.recovered.Store(true)
	reachReset(clk)
	run.awaitEnd(t, trip, "the fallback's call resumes at the reset")
}

// quotaFallbackAdapter scripts the fallback-elapsed scenario at the adapter
// level, where the request's model is visible: the primary model parks, then
// fails permanently; every other model (the fallback) meets the usage limit.
type quotaFallbackAdapter struct {
	lim            error
	primaryHeld    chan struct{}
	releasePrimary chan struct{}
	once           sync.Once
	recovered      atomic.Bool
}

func (*quotaFallbackAdapter) Name() string { return "openai" }

func (a *quotaFallbackAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, llm.ErrStreamUnsupported
}

func (a *quotaFallbackAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	st := llm.NewChanStream(cancel)
	go func() {
		defer st.CloseSend()
		switch req.Model {
		case "gpt-5.2":
			a.once.Do(func() { close(a.primaryHeld) })
			select {
			case <-a.releasePrimary:
				st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil)})
			case <-streamCtx.Done():
			}
		default:
			if a.recovered.Load() {
				call := communicateCall("fallback-done", "back at work")
				sendCommunicatePreview(st, call)
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
				finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
				return
			}
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: a.lim})
		}
	}()
	return st, nil
}

// A wait starting less than a millisecond before its reset is still a start:
// its announcement must not truncate the sub-millisecond delay to zero,
// because zero is the WAKE's meaning and a client would clear a countdown
// for a call still waiting (a delegate held at retaking its drive slot can
// wait real time after the reset). The encoded delay rounds up to at least
// 1ms; the exact resume instant rides resumesAt untouched.
func TestSubMillisecondWaitStartStillAnnouncesAWait(t *testing.T) {
	s, clk, _, _ := newAttentionLivelockSession(t, usageLimitError(t, "openai", quotaResetAt))
	var announcements quotaWaitAnnouncements
	s.ConsumeEventsLossless(announcements.consume, func() {})
	trip := tripwireCtx(t).Done()
	// Half a millisecond before the reset: a positive wait whose delay
	// truncates to zero on the wire.
	clk.Advance(quotaResetAt.Sub(clk.Now()) - 500*time.Microsecond)
	clk.Drain()
	wakes := s.quotaWakeCount()
	limit := usageLimitError(t, "openai", quotaResetAt)
	retry := make(chan bool, 1)
	go func() {
		again, err := s.waitOutUsageLimit(context.Background(), limit, "gpt-5.6", wakes, 0)
		retry <- again && err == nil
	}()
	announcements.awaitLen(t, 1)
	got := announcements.snapshot()
	if got[0].DelayMS < 1 {
		t.Fatalf("a wait starting 0.5ms before its reset announced a %dms delay, want at least 1ms: zero is the wake's meaning", got[0].DelayMS)
	}
	if got[0].ResumesAt != quotaResetAt.UnixMilli() {
		t.Fatalf("the start announced resumesAt %d, want the exact reset instant %d", got[0].ResumesAt, quotaResetAt.UnixMilli())
	}
	// The half-millisecond timer fires and the wait ends as a wake.
	reachReset(clk)
	select {
	case <-retry:
	case <-trip:
		t.Fatal("the sub-millisecond wait never ended at its reset")
	}
	announcements.awaitLen(t, 2)
	wake := announcements.snapshot()[1]
	if wake.DelayMS != 0 || wake.ResumesAt != 0 {
		t.Fatalf("the wake = %+v, want zero delay and no resume instant", wake)
	}
}

// The wait-start announcement's elapsed sample is the call's real elapsed
// time at the limit — time the call already spent in the model before the
// quota hit, which the chip renders beside the wait — not zero (scenario
// 20). The call here streams content and then meets the limit mid-stream,
// with the session clock advanced while it runs, so the sample is exactly the
// time spent: 90 seconds.
func TestWaitStartAnnouncesTheCallsRealElapsedSample(t *testing.T) {
	limit := usageLimitError(t, "openai", quotaResetAt)
	s, clk, _, adapter := newAttentionLivelockSession(t, nil)
	var announcements quotaWaitAnnouncements
	s.ConsumeEventsLossless(announcements.consume, func() {})
	// The call streams content, then meets the limit mid-stream once the test
	// has let the clock run: the elapsed sample must span the streamed work.
	streamed := make(chan struct{})
	release := make(chan struct{})
	adapter.mu.Lock()
	adapter.streamErr = nil
	adapter.streamScript = func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, Delta: "working on it"})
		close(streamed)
		<-release
		st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: limit})
	}
	adapter.mu.Unlock()
	trip := tripwireCtx(t).Done()
	run := startInput(context.Background(), s, "start the work", EntryUserInput)
	select {
	case <-streamed:
	case <-trip:
		t.Fatal("the call never streamed before meeting the limit")
	}
	clk.Advance(90 * time.Second)
	clk.Drain()
	close(release)
	run.awaitQuotaWait(t, s)
	// The wait's state publishes before its start event reaches this
	// consumer, so the announcement is awaited, not assumed.
	announcements.awaitLen(t, 1)

	started := announcements.snapshot()
	if len(started) != 1 {
		t.Fatalf("wait start announcements = %+v, want one", started)
	}
	if got, want := started[0].GroupElapsedMS, int64(90_000); got != want {
		t.Fatalf("wait start elapsed sample = %d ms, want %d: the call's real elapsed time at the limit", got, want)
	}

	recoverProvider(adapter)
	reachReset(clk)
	run.awaitEnd(t, trip, "the call resumes at the reset")
}

func legacyManagerParent(t *testing.T, stateDir, marker, input string) (id, prompt string, baseline envctx.Snapshot) {
	t.Helper()
	parent := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{
		MaxSubagentDepth: 2, Manager: true, ForceRealIO: true,
		UserInstructionOverride: marker,
		testOnly:                testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	}))
	defer parent.Close()
	parent.appendTurn(schema.TurnUserInput, llm.User(input))
	return parent.ID(), parent.cachedSystemPrompt, parent.Meta().LaunchEnvBaseline
}

func TestUnrestoredLegacyManagerForkAsideDiscardsParentPrompt(t *testing.T) {
	t.Parallel()
	const parentMarker = "LEGACY_MANAGER_ANCESTOR_MARKER_7f12"
	stateDir := t.TempDir()
	parentID, parentPrompt, parentBaseline := legacyManagerParent(t, stateDir, parentMarker, "fork me")

	// Create an ordinary fork from the Manager, then plant the pre-#6959 legacy
	// shape on disk and leave it UNRESTORED (LaunchSystemPrompt == "").
	legacyForkID, err := ForkSession(stateDir, parentID, 1, "legacy fork", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	rewriteLegacyForkHeader(t, stateDir, legacyForkID, parentPrompt)
	legacyMeta, err := schema.LoadSessionMeta(stateDir, legacyForkID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(legacyFork): %v", err)
	}
	staleBaseline := parentBaseline
	staleBaseline.Model = "legacy-unrestored-manager-model"
	legacyMeta.LaunchSystemPrompt = ""
	legacyMeta.LaunchEnvBaseline = staleBaseline
	if err := schema.SaveSessionMeta(stateDir, legacyMeta); err != nil {
		t.Fatalf("SaveSessionMeta(legacyFork): %v", err)
	}

	// Open an aside (--resume-with matching config) from the unrestored legacy fork.
	asideCfg := legacyMeta.Config.Clone()
	asideID, err := AsideSessionWithConfig(stateDir, legacyForkID, asideCfg)
	if err != nil {
		t.Fatalf("AsideSessionWithConfig: %v", err)
	}
	if hdr := sessionHeader(t, stateDir, asideID); hdr.SystemPrompt != "" {
		t.Fatalf("aside of unrestored legacy manager fork copied header prompt %q, want empty", hdr.SystemPrompt)
	}
	asideMeta, err := schema.LoadSessionMeta(stateDir, asideID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(aside): %v", err)
	}
	if asideMeta.LaunchEnvBaseline != (envctx.Snapshot{}) {
		t.Fatalf("aside baseline = %+v, want zero snapshot", asideMeta.LaunchEnvBaseline)
	}

	restored := restorePromptState(t, stateDir, asideMeta, t.TempDir())
	if restored.cachedSystemPrompt == parentPrompt || restored.Meta().LaunchSystemPrompt != restored.cachedSystemPrompt {
		t.Fatalf("restored aside kept parent Manager prompt or failed to persist LaunchSystemPrompt:\n%s", restored.cachedSystemPrompt)
	}
}

func TestRecoveredForkChildRejectsPreRecoveryDescendantHeader(t *testing.T) {
	t.Parallel()
	const managerMarker = "RECOVERED_ANCESTOR_MANAGER_MARKER_5e21"
	stateDir := t.TempDir()
	managerID, managerPrompt, _ := legacyManagerParent(t, stateDir, managerMarker, "fork 1")

	// Fork1 was created from Manager before #6959, then Fork2 was forked from Fork1
	// before #6959 (both headers copied managerPrompt, both LaunchSystemPrompt == "").
	fork1ID, err := ForkSession(stateDir, managerID, 1, "fork1", "")
	if err != nil {
		t.Fatalf("ForkSession(fork1): %v", err)
	}
	rewriteLegacyForkHeader(t, stateDir, fork1ID, managerPrompt)
	fork2ID, err := ForkSession(stateDir, fork1ID, 1, "fork2", "")
	if err != nil {
		t.Fatalf("ForkSession(fork2): %v", err)
	}
	rewriteLegacyForkHeader(t, stateDir, fork2ID, managerPrompt)

	// Resume Fork1 on the new build: it recovers and persists its non-Manager LaunchSystemPrompt.
	fork1Meta, err := schema.LoadSessionMeta(stateDir, fork1ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(fork1): %v", err)
	}
	restoredFork1 := restorePromptState(t, stateDir, fork1Meta, t.TempDir())
	fork1Prompt := restoredFork1.cachedSystemPrompt
	if fork1Prompt == managerPrompt || restoredFork1.Meta().LaunchSystemPrompt != fork1Prompt {
		t.Fatalf("fork1 did not recover its own non-Manager prompt")
	}
	restoredFork1.Close()

	// Later resume Fork2 (saved pre-recovery with managerPrompt in its header):
	// Fork2 must compare against Fork1's recovered LaunchSystemPrompt and recover too.
	fork2Meta, err := schema.LoadSessionMeta(stateDir, fork2ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(fork2): %v", err)
	}
	restoredFork2 := restorePromptState(t, stateDir, fork2Meta, t.TempDir())
	if restoredFork2.cachedSystemPrompt == managerPrompt {
		t.Fatalf("fork2 kept stale Manager prompt from pre-recovery header instead of recovering:\n%s", restoredFork2.cachedSystemPrompt)
	}
	if restoredFork2.Meta().LaunchSystemPrompt != restoredFork2.cachedSystemPrompt {
		t.Fatalf("fork2 did not persist recovered LaunchSystemPrompt")
	}
}

func TestForkSession_RestorePreservesAcceptedInputBudget(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	parentMeta, err := schema.LoadSessionMeta(stateDir, parentID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(parent): %v", err)
	}
	parentMeta.Config = (SessionConfig{MaxTurns: 7}).toSnapshot()
	if err := schema.SaveSessionMeta(stateDir, parentMeta); err != nil {
		t.Fatalf("SaveSessionMeta(parent): %v", err)
	}

	childID, err := ForkSession(stateDir, parentID, 3, "second task, edited", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, childID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	if childMeta.AcceptedInputTurns != 2 {
		t.Fatalf("child accepted input turns = %d, want 2", childMeta.AcceptedInputTurns)
	}

	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "done")
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	restored := restoreBudgetSession(t, client, childMeta, stateDir)

	restored.mu.Lock()
	acceptedAtRestore := restored.turns
	restored.mu.Unlock()
	if acceptedAtRestore != 2 {
		t.Fatalf("restored accepted input turns = %d, want 2", acceptedAtRestore)
	}
	rootWarning := expectedBudgetWarning(t, 7, acceptedAtRestore, false)
	if got := countBudgetSteering(budgetHistory(restored), rootWarning); got != 0 {
		t.Fatalf("warning count before first restored input = %d, want 0", got)
	}

	for i := range 5 {
		if _, err := restored.ProcessInput(context.Background(), "continued input", nil); err != nil {
			t.Fatalf("ProcessInput(%d): %v", i+1, err)
		}
		if i == 0 {
			requests := adapter.Requests()
			if len(requests) != 1 || !requestHasExactUserMessage(requests[0], rootWarning) {
				t.Fatalf("first restored request missing five-turn warning: %+v", requests)
			}
		}
	}
	if got := countBudgetSteering(budgetHistory(restored), rootWarning); got != 1 {
		t.Fatalf("warning count after budget use = %d, want 1", got)
	}
	restored.mu.Lock()
	acceptedAtLimit := restored.turns
	restored.mu.Unlock()
	if acceptedAtLimit != 7 {
		t.Fatalf("accepted input turns at limit = %d, want 7", acceptedAtLimit)
	}

	out, err := restored.ProcessInput(context.Background(), "over budget", nil)
	if out != "" {
		t.Fatalf("over-budget output = %q, want empty", out)
	}
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 7, false)
	if got := len(adapter.Requests()); got != 5 {
		t.Fatalf("model requests after rejected input = %d, want 5", got)
	}
}

func sessionHeader(t *testing.T, stateDir, id string) transcript.Header {
	t.Helper()
	hdr, _, _, err := transcriptview.ReadTranscript(t.Context(), schema.SessionTranscriptPath(stateDir, id), stateDir)
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript(%s): %v", id, err)
	}
	return hdr
}

// rewriteLegacyForkHeader rewrites an existing transcript header on disk to
// simulate a pre-#6959 fork whose header copied parentHeader.SystemPrompt
// unconditionally while meta.LaunchSystemPrompt remained empty.
func rewriteLegacyForkHeader(t *testing.T, stateDir, childID string, legacyPrompt string) {
	t.Helper()
	tpath := schema.SessionTranscriptPath(stateDir, childID)
	hdr, entries, _, err := transcriptview.ReadTranscript(t.Context(), tpath, stateDir)
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript(%s): %v", childID, err)
	}
	hdr.SystemPrompt = legacyPrompt
	if err := os.Remove(tpath); err != nil {
		t.Fatalf("remove transcript: %v", err)
	}
	tw, err := transcript.NewWriter(tpath, hdr)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	for _, entry := range entries {
		if _, err := tw.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLegacyMismatchedForkRestoreDiscardsParentPromptAndPersistsChildPrompt(t *testing.T) {
	t.Parallel()
	const parentMarker = "LEGACY_PARENT_PROMPT_MARKER_41a8"
	const childMarker = "LEGACY_CHILD_PROMPT_MARKER_9c3e"

	for _, tc := range []struct {
		name       string
		makeParent func(t *testing.T, stateDir string) (parentID, parentPrompt string, parentBaseline envctx.Snapshot)
		makeChild  func(t *testing.T, stateDir, parentID string) string
		checkChild func(t *testing.T, parentPrompt, childPrompt string)
	}{
		{
			name: "manager",
			makeParent: func(t *testing.T, stateDir string) (string, string, envctx.Snapshot) {
				return legacyManagerParent(t, stateDir, parentMarker, "fork me")
			},
			makeChild: func(t *testing.T, stateDir, parentID string) string {
				childID, err := ForkSession(stateDir, parentID, 1, "forked from manager", "")
				if err != nil {
					t.Fatalf("ForkSession: %v", err)
				}
				return childID
			},
			checkChild: func(t *testing.T, parentPrompt, childPrompt string) {
				if childPrompt == parentPrompt {
					t.Fatalf("restored manager fork kept parent Manager prompt verbatim:\n%s", childPrompt)
				}
			},
		},
		{
			name: "resume-with-plugins-and-agent-changed",
			makeParent: func(t *testing.T, stateDir string) (string, string, envctx.Snapshot) {
				parent := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{
					MaxSubagentDepth: 2, ForceRealIO: true,
					AgentName:               "default",
					PluginDirs:              []string{"/plugins/old"},
					UserInstructionOverride: parentMarker,
					testOnly:                testConfig{skipGitSnapshot: true, noSyncJobStore: true},
				}))
				parent.appendTurn(schema.TurnUserInput, llm.User("aside me"))
				pID, prompt, base := parent.ID(), parent.cachedSystemPrompt, parent.Meta().LaunchEnvBaseline
				parent.Close()
				return pID, prompt, base
			},
			makeChild: func(t *testing.T, stateDir, parentID string) string {
				cfg := (SessionConfig{
					MaxSubagentDepth:        2,
					AgentName:               "other-agent",
					PluginDirs:              []string{"/plugins/fresh"},
					UserInstructionOverride: childMarker,
				}).toSnapshot()
				childID, err := AsideSessionWithConfig(stateDir, parentID, cfg)
				if err != nil {
					t.Fatalf("AsideSessionWithConfig: %v", err)
				}
				return childID
			},
			checkChild: func(t *testing.T, _, childPrompt string) {
				if strings.Contains(childPrompt, parentMarker) || !strings.Contains(childPrompt, childMarker) {
					t.Fatalf("restored --resume-with fork kept parent prompt instead of child prompt:\n%s", childPrompt)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			parentID, parentPrompt, parentBaseline := tc.makeParent(t, stateDir)
			childID := tc.makeChild(t, stateDir, parentID)

			// Plant the pre-#6959 legacy shape on disk: parent's prompt in child header,
			// empty LaunchSystemPrompt, and parent's LaunchEnvBaseline (with a marker model
			// to prove a mismatched parent baseline is ignored on recovery).
			rewriteLegacyForkHeader(t, stateDir, childID, parentPrompt)
			childMeta, err := schema.LoadSessionMeta(stateDir, childID)
			if err != nil {
				t.Fatalf("LoadSessionMeta(child): %v", err)
			}
			staleBaseline := parentBaseline
			staleBaseline.Model = "legacy-mismatched-parent-model"
			childMeta.LaunchSystemPrompt = ""
			childMeta.LaunchEnvBaseline = staleBaseline
			if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
				t.Fatalf("SaveSessionMeta(child): %v", err)
			}

			// First restore: discards legacy parent header, renders child's own prompt,
			// persists LaunchSystemPrompt, and seeds child's own LaunchEnvBaseline.
			restored := restorePromptState(t, stateDir, childMeta, t.TempDir())
			childPrompt := restored.cachedSystemPrompt
			tc.checkChild(t, parentPrompt, childPrompt)
			if !restored.systemPromptFrozen {
				t.Fatal("recovered child prompt is not frozen")
			}
			savedMeta := restored.Meta()
			if savedMeta.LaunchSystemPrompt != childPrompt {
				t.Fatalf("LaunchSystemPrompt = %q, want %q", savedMeta.LaunchSystemPrompt, childPrompt)
			}
			if savedMeta.LaunchEnvBaseline.Model == staleBaseline.Model || savedMeta.LaunchEnvBaseline.Model == "" {
				t.Fatalf("LaunchEnvBaseline.Model = %q, want child's own baseline (not stale %q)", savedMeta.LaunchEnvBaseline.Model, staleBaseline.Model)
			}
			restored.Close()

			// Second restore: LaunchSystemPrompt is authoritative over the legacy header
			// that remains on disk, and stays frozen.
			reloadedMeta, err := schema.LoadSessionMeta(stateDir, childID)
			if err != nil {
				t.Fatalf("LoadSessionMeta(reloaded): %v", err)
			}
			restored2 := restorePromptState(t, stateDir, reloadedMeta, t.TempDir())
			if restored2.cachedSystemPrompt != childPrompt || !restored2.systemPromptFrozen {
				t.Fatalf("second restore did not freeze recovered child prompt verbatim:\ngot:\n%s\nwant:\n%s", restored2.cachedSystemPrompt, childPrompt)
			}
			if restored2.Meta().LaunchSystemPrompt != childPrompt {
				t.Fatalf("second restore cleared LaunchSystemPrompt: got %q, want %q", restored2.Meta().LaunchSystemPrompt, childPrompt)
			}
			restored2.Close()

			// Forking the recovered child inherits the recovered child prompt (from
			// LaunchSystemPrompt), NOT the legacy parent prompt still in child's header.
			grandchildID, err := ForkSession(stateDir, childID, 1, "grandchild", "")
			if err != nil {
				t.Fatalf("ForkSession(grandchild): %v", err)
			}
			if hdr := sessionHeader(t, stateDir, grandchildID); hdr.SystemPrompt != childPrompt {
				t.Fatalf("grandchild header prompt = %q, want recovered child prompt %q", hdr.SystemPrompt, childPrompt)
			}
			grandchildMeta, err := schema.LoadSessionMeta(stateDir, grandchildID)
			if err != nil {
				t.Fatalf("LoadSessionMeta(grandchild): %v", err)
			}
			if grandchildMeta.LaunchEnvBaseline != savedMeta.LaunchEnvBaseline {
				t.Fatalf("grandchild baseline = %+v, want %+v", grandchildMeta.LaunchEnvBaseline, savedMeta.LaunchEnvBaseline)
			}
		})
	}
}

// A cross-provider fork regenerates its launch system prompt for the target
// provider on restore instead of keeping the parent's provider-specific prompt
// (including its surface project doc files).
func TestCrossProviderForkRegeneratesProviderPromptOnRestore(t *testing.T) {
	t.Parallel()
	const claudeDocSentinel = "ANTHROPIC_CLAUDE_DOC_SENTINEL_7a2c"
	const agentsDocSentinel = "SHARED_AGENTS_DOC_SENTINEL_4b19"
	stateDir := t.TempDir()
	workDir := t.TempDir()
	writeTestFile(t, filepath.Join(workDir, "AGENTS.md"), agentsDocSentinel)
	writeTestFile(t, filepath.Join(workDir, "CLAUDE.md"), claudeDocSentinel)

	parentClient := llm.NewClient()
	parentClient.Register(&fakeAdapter{name: "openai"})
	parent, err := NewSession(parentClient, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		StateDir:    stateDir,
		ForceRealIO: true,
		testOnly:    testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	parent.appendTurn(schema.TurnUserInput, llm.User("start"))
	parentID, parentPrompt := parent.ID(), parent.cachedSystemPrompt
	parent.Close()
	if strings.Contains(parentPrompt, claudeDocSentinel) {
		t.Fatalf("setup: OpenAI parent prompt unexpectedly included CLAUDE.md sentinel")
	}

	childID, err := ForkSession(stateDir, parentID, 1, "continue on anthropic", "", WithForkModel("anthropic", "claude-opus-4-5"))
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if hdr := sessionHeader(t, stateDir, childID); hdr.SystemPrompt != "" {
		t.Fatalf("cross-provider child header inherited SystemPrompt, want empty for regenerate on restore")
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, childID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	if childMeta.LaunchEnvBaseline != (envctx.Snapshot{}) {
		t.Fatalf("cross-provider child LaunchEnvBaseline = %+v, want zero", childMeta.LaunchEnvBaseline)
	}

	anthropicProfile, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("provider.Resolve(anthropic): %v", err)
	}
	childClient := llm.NewClient()
	childClient.Register(&fakeAdapter{name: "anthropic"})
	restored, err := RestoreSessionFromMetaWithConfig(
		childClient,
		anthropicProfile,
		execenv.NewLocalExecutionEnvironment(workDir),
		childMeta,
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if !restored.systemPromptFrozen || restored.cachedSystemPrompt == parentPrompt {
		t.Fatalf("restored cross-provider fork did not render a fresh frozen prompt (frozen=%t)", restored.systemPromptFrozen)
	}
	if !strings.Contains(restored.cachedSystemPrompt, claudeDocSentinel) || !strings.Contains(restored.cachedSystemPrompt, agentsDocSentinel) {
		t.Fatalf("restored Anthropic fork prompt did not load CLAUDE.md + AGENTS.md:\n%s", restored.cachedSystemPrompt)
	}
	if saved := restored.Meta(); saved.LaunchSystemPrompt != restored.cachedSystemPrompt {
		t.Fatalf("restored child meta LaunchSystemPrompt did not persist regenerated prompt")
	}
}

// restoreSavedSession restores a session from its files on disk, with a model
// that answers every request and records it.
func restoreSavedSession(t *testing.T, stateDir, id string) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("restore session: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

// appendSavedTurn appends a turn to a session's transcript while no session
// runs it.
func appendSavedTurn(t *testing.T, stateDir, id string, turn schema.Turn) {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, id), id)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append turn: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
}

// Attention a copied prefix still owes belongs to the source session: it wakes
// the source and never the copy. The copy's model reads it with the person's
// next message, and attention the copy is owed itself wakes it as usual.
func TestCopiedSessionLeavesInheritedAttentionToItsSource(t *testing.T) {
	t.Parallel()
	const reportID = "delegate:dlg_source/delivery/1"
	const reportText = `<delegate-notification delegate_id="dlg_source" kind="report">SOURCE_REPORT</delegate-notification>`

	for name, tc := range map[string]struct {
		after []schema.Turn // recorded behind the report before the copy is taken
		copy  func(stateDir, sourceID string) (string, error)
	}{
		"aside": {
			copy: func(stateDir, sourceID string) (string, error) { return AsideSession(stateDir, sourceID) },
		},
		"aside after a compaction": {
			after: []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nearlier work\n[END SUMMARY]"))},
			copy:  func(stateDir, sourceID string) (string, error) { return AsideSession(stateDir, sourceID) },
		},
		"edit fork": {
			after: []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("third task"))},
			copy: func(stateDir, sourceID string) (string, error) {
				id, _, err := ForkSessionAtUserTurn(stateDir, sourceID, 6, "")
				return id, err
			},
		},
		"copy of a copy": {
			copy: func(stateDir, sourceID string) (string, error) {
				id, err := AsideSession(stateDir, sourceID)
				if err != nil {
					return "", err
				}
				return AsideSession(stateDir, id)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir, sourceID := transcripttest.BuildParentSession(t)
			report := schema.NewTurn(schema.TurnSteering, llm.User(reportText))
			report.AttentionID = reportID
			for _, turn := range append([]schema.Turn{report}, tc.after...) {
				appendSavedTurn(t, stateDir, sourceID, turn)
			}
			copyID, err := tc.copy(stateDir, sourceID)
			if err != nil {
				t.Fatalf("copy session: %v", err)
			}

			source, _ := restoreSavedSession(t, stateDir, sourceID)
			if wake, _, pending := attentionRailState(source); !wake || pending != 1 {
				t.Errorf("restarted source: wake %t with %d pending, want its report to wake it", wake, pending)
			}

			copied, adapter := restoreSavedSession(t, stateDir, copyID)
			if wake, _, pending := attentionRailState(copied); wake || pending != 0 || copied.sessionWorkPending() {
				t.Errorf("restored copy: wake %t with %d pending, want nothing to start a turn", wake, pending)
			}
			if _, err := copied.ProcessInput(t.Context(), "a question of my own", nil); err != nil {
				t.Fatalf("process the person's message: %v", err)
			}
			if !slices.ContainsFunc(adapter.Requests(), func(req llm.Request) bool {
				carries := func(text string) bool {
					return slices.ContainsFunc(req.Messages, func(m llm.Message) bool { return strings.Contains(m.Text(), text) })
				}
				return carries("SOURCE_REPORT") && carries("a question of my own")
			}) {
				t.Error("no request carried the inherited report together with the person's message")
			}

			armOneRootAttention(t, copied, "dlg_own", "delegate:dlg_own/delivery/1")
			if wake, _, pending := attentionRailState(copied); !wake || pending != 1 {
				t.Errorf("copy's own report: wake %t with %d pending, want it to wake the copy", wake, pending)
			}
			copied.Close()
			restarted, _ := restoreSavedSession(t, stateDir, copyID)
			if wake, _, pending := attentionRailState(restarted); !wake || pending != 1 {
				t.Errorf("restarted copy: wake %t with %d pending, want its own report alone to wake it", wake, pending)
			}
		})
	}
}

// A restored meta.json is untrusted input: a pre-normalization file may carry
// a mixed-case level or disable alias (canonicalized), and a corrupted or
// retired level falls back to unset — resuming with the default beats
// bricking the session or letting garbage reach a provider. A level the
// restored model itself advertises is none of those: the provider takes what
// its own ladder lists, so it survives the sanitize.
func TestRestoreSession_SanitizesReasoningEffort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		persisted  string
		levels     []string // when set, the restored model advertises exactly these levels
		wantEffort string   // "" means no reasoning control reaches the request
	}{
		// A disable alias canonicalizes to the off level; a level survives
		// its casing; garbage is dropped and the session takes the default
		// every unconfigured session gets (medium, on gpt-5.2's ladder).
		{name: "disable alias canonicalizes to the off level", persisted: "OFF", wantEffort: "none"},
		{name: "mixed-case level canonicalizes", persisted: "High", wantEffort: "high"},
		{name: "garbage falls back to the default", persisted: "ultra", wantEffort: "medium"},
		// A provider-only level survives when the restored model's ladder
		// lists it (gpt-6.3-astra's "persistent"), and still falls back on a
		// model that does not.
		{name: "a level the restored model advertises survives", persisted: "persistent", levels: []string{"persistent", "low", "medium", "high"}, wantEffort: "persistent"},
		{name: "a provider-only level on a model without it falls back", persisted: "persistent", wantEffort: "medium"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
			c.Register(f)

			meta := schema.SessionMeta{
				// Unpersisted sessions of one process share a state root, and each
				// removes its own work dir when it closes.
				ID:        identifier.MustNewSessionID(),
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{ReasoningEffort: tc.persisted},
			}
			profile := NewOpenAIProfile("gpt-5.2")
			if tc.levels != nil {
				profile = withEffortLevels(profile, tc.levels...)
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			reqs := f.Requests()
			if len(reqs) == 0 {
				t.Fatal("no requests recorded")
			}
			got := ""
			if reqs[0].ReasoningEffort != nil {
				got = *reqs[0].ReasoningEffort
			}
			if got != tc.wantEffort {
				t.Fatalf("ReasoningEffort = %q, want %q", got, tc.wantEffort)
			}
		})
	}
}

// The saved effort is judged against the restored model's ladder as the
// launcher's live listing resolved it, so a level only that listing
// advertises survives a restart instead of being cleared.
func TestRestoreSession_KeepsEffortTheLiveListingAdvertises(t *testing.T) {
	t.Parallel()
	const protocolID = "test-proto-agent-restore-live-effort-ladder"
	stagedCodexProtocol(protocolID)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "codex-plan" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	// The launcher's listing applied a ladder the catalog row lacks.
	r.ApplyLive("codex-plan", []registry.Model{{ID: "gpt-6-astra", Caps: registry.Caps{EffortValues: []string{"persistent", "low", "medium", "high"}}}})
	res, err := r.Resolve("codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("resolve row: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "codex-plan",
		Model:     "gpt-reserve",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "persistent"},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StartupModelListing: &StartupModelListing{
			Instance: "codex-plan",
			Listing:  llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{res}},
		},
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("restored reasoning effort = %q, want the level the live listing advertises", got)
	}
}

// A saved level only the live listing advertises outlives a failed listing
// lookup: the catalog row that stands in cannot rule it out, so the choice is
// kept for the next healthy start (requests run at the model's default
// meanwhile) instead of being cleared and persisted for good.
func TestRestoreSession_KeepsAnUnverifiedEffortWhenTheListingLookupFails(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex"},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		adapter := &fakeAdapter{name: inst.Name}
		if inst.Name == "codex-plan" {
			// The instance's listing lookup fails transiently, so restore
			// continues on the catalog row, which cannot judge the saved level.
			adapter.liveModels = func(context.Context) ([]registry.Model, error) {
				return nil, errors.New("listing unavailable")
			}
		}
		client.Register(adapter)
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "codex-plan",
		Model:     "gpt-6-astra",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "persistent"},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("restored reasoning effort = %q, want the saved level kept for the next healthy listing", got)
	}
}

// TestRestoreSessionWithModelChange_RevalidatesFallbacksPerEntry pins the
// resume-with-a-different-model fallback contract: the saved list was
// validated against a model the session no longer runs, so the same
// per-entry revalidation a mid-session switch applies runs before the
// all-or-nothing startup check — compatible entries stay, incompatible ones
// drop, and a valid pick no longer strands the session. An ordinary resume
// (the persisted model unchanged) keeps the strict all-or-nothing validation.
func TestRestoreSessionWithModelChange_RevalidatesFallbacksPerEntry(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()

	changed := schema.SessionMeta{
		ID:        "01RESTOREMODELFB0000001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"openai/gpt-4o-mini", "anthropic/claude-haiku-test"},
		},
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, newAnthropicProfile("claude-pick")), execenv.NewLocalExecutionEnvironment(t.TempDir()), changed, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("restore with an explicit model change: %v", err)
	}
	defer restored.Close()
	if got := restored.cfg.ModelFallbacks; len(got) != 1 || got[0] != "anthropic/claude-haiku-test" {
		t.Fatalf("restored model_fallbacks = %v, want only the compatible anthropic/claude-haiku-test", got)
	}
	if got := restored.lastDroppedModelFallbacks; len(got) != 1 || got[0] != "openai/gpt-4o-mini" {
		t.Fatalf("dropped fallbacks = %v, want the incompatible openai/gpt-4o-mini surfaced in the session diagnostics", got)
	}

	ordinary := schema.SessionMeta{
		ID:        "01RESTOREMODELFB0000002",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"anthropic/claude-haiku-test"},
		},
	}
	if _, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), ordinary, RestoreSessionConfig{}); err == nil {
		t.Fatal("ordinary restore accepted a cross-surface fallback, want the strict all-or-nothing validation")
	}
}

// TestRestoreWithModelChangeRefusesUnlistedPick pins that an explicit pick on
// a resume faces the same live-listing membership judgment the live setter
// applies: a model that resolves in the catalog but is absent from the
// instance's usable live listing must refuse the restore before the session
// starts. The hub's launch preflight cannot catch this shape — judging a
// command-backed credential's live listing would run the credential command
// in the hub process — so the restore is the refusal point.
func TestRestoreWithModelChangeRefusesUnlistedPick(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The instance's live listing carries the persisted model but not the pick.
	client.Register(newFakeEnumerableAdapter("openai", "gpt-5.2"))
	meta := schema.SessionMeta{
		ID:        "01PICKLIVEMEMBERSHIP001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1,
	}
	_, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-9.9-unlisted")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{},
	)
	if err == nil {
		t.Fatal("restore accepted a picked model the instance's live listing does not carry, want the pick refused before the session starts")
	}
}

// TestRestoreWithSelectedSavedModelRefusesUnlistedPick pins the picker's
// re-selection shape: the web picker submits its row even when it equals the
// saved model, so an explicit selection runs the membership judgment on the
// identity it selected — the instance's usable live listing may have dropped
// a model the static catalog still offers. An ordinary resume that supplies
// no model keeps the fail-open form.
func TestRestoreWithSelectedSavedModelRefusesUnlistedPick(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The instance's usable live listing no longer carries the saved model.
	client.Register(newFakeEnumerableAdapter("openai", "gpt-5.5"))
	meta := schema.SessionMeta{
		ID:        "01PICKSAVEDMODELUNLIST01",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1,
	}
	_, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{SelectedModel: true},
	)
	if err == nil {
		t.Fatal("re-selecting the saved model accepted a pick the instance's live listing no longer carries, want the restore refused")
	}
	relived, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{},
	)
	if err != nil {
		t.Fatalf("ordinary resume without a model was refused: %v", err)
	}
	relived.Close()
}

// TestRestorePersistsModelChangeBeforeAck pins that the picked model reaches
// meta.json during the restore itself: the fold acknowledges the pick when
// the resumed daemon reports ready, so a daemon that exits before the next
// periodic save must not leave the acknowledged choice reverted on the next
// resume. The live setter's switch already flushes meta on commit
// (applyModelSwitch); the restore earns the same durability.
func TestRestorePersistsModelChangeBeforeAck(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	meta := schema.SessionMeta{
		ID:        "01PICKPERSISTBEFOREACK01",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Name:      "Prior session",
		TurnCount: 1,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("seed the dead daemon's meta: %v", err)
	}
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("prior task"))}
	transcripttest.SeedTranscript(t, stateDir, meta, history...)
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.5-picked")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("restore on the picked model: %v", err)
	}
	defer restored.Close()
	// The daemon dies before any periodic save or a graceful close's flush:
	// the ack must not depend on either. What is on disk right now is what a
	// subsequent resume would read.
	persisted, err := schema.LoadSessionMeta(stateDir, meta.ID)
	if err != nil {
		t.Fatalf("reload meta after the exit: %v", err)
	}
	if persisted.Model != "gpt-5.5-picked" {
		t.Fatalf("persisted model after the exit = %q, want the acknowledged pick gpt-5.5-picked", persisted.Model)
	}
	// The next resume lands on the pick instead of silently reverting it.
	relived, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile(persisted.Model)),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		persisted,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("resume after the exit: %v", err)
	}
	defer relived.Close()
	if relived.profile.Model() != "gpt-5.5-picked" {
		t.Fatalf("resumed model = %q, want the acknowledged pick", relived.profile.Model())
	}
}

// TestRestoreMeasurementSeedsOnlyForTheSavedTarget drives the resume path the
// contextmgr tests only split up: a restored session seeds the saved input count
// when it resumes on the target that produced it, and drops it when the resume
// switches models.
func TestRestoreMeasurementSeedsOnlyForTheSavedTarget(t *testing.T) {
	const saved = 5000
	for _, tc := range []struct {
		name       string
		resume     string
		wantSeeded bool
	}{
		{name: "same target", resume: "gpt-5.2", wantSeeded: true},
		{name: "different model", resume: "gpt-5.2-mini", wantSeeded: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			sess := newSession(t, withStateDir(stateDir), withSteps(func(llm.Request) llm.Response {
				resp := agenttest.FinalResponse("done")
				resp.Usage.InputTokens = saved
				return resp
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			meta := sess.Meta()
			if meta.LastInputTokens != saved {
				t.Fatalf("meta LastInputTokens = %d, want %d", meta.LastInputTokens, saved)
			}
			if meta.LastInputMeasuredLen == nil || meta.LastInputAnchor == "" || meta.LastInputTarget == "" {
				t.Fatalf("meta did not persist the measurement prefix: len=%v anchor=%q target=%q", meta.LastInputMeasuredLen, meta.LastInputAnchor, meta.LastInputTarget)
			}
			sess.Close()

			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("again") }))
			restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile(tc.resume)), execenv.NewLocalExecutionEnvironment(stateDir), meta, RestoreSessionConfig{
				StateDir: stateDir,
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer restored.Close()

			metrics, _ := restored.ContextStatus()
			if tc.wantSeeded {
				if metrics.Used <= saved {
					t.Fatalf("ContextStatus after restore = %d, want more than the saved %d: the reply appended after the measured prefix was not priced on top of it", metrics.Used, saved)
				}
				if metrics.Used > saved+64 {
					t.Fatalf("ContextStatus after restore = %d, want at most %d: the restored history was re-estimated on top of the saved count", metrics.Used, saved+64)
				}
				return
			}
			if metrics.Used >= saved {
				t.Fatalf("ContextStatus after a model switch = %d, want less than the old target's saved %d: a count from another model was inherited", metrics.Used, saved)
			}
		})
	}
}

// A recovery rerun runs a crashed input again under its TurnID without
// recording its user input again, so only the transcript's reopen marker
// separates its rounds from the crashed attempt. A failed rerun without a
// pending ask rests idle both live and after restore.
func TestRestoreRerunAfterStopBlockRestsIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The first attempt offers a visible reply; a Stop hook
	// sends the input on, and the process dies with the next round in flight.
	inSecondRound := make(chan struct{})
	var calls atomic.Int32
	first := newSessionScriptAdapter("openai")
	first.otherwise = func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 {
			// The session namer, not the turn.
			return llm.Response{Message: llm.Assistant("a name")}, nil
		}
		if calls.Add(1) == 1 {
			return quietYieldResponse("blocked", `{"content":"which?"}`), nil
		}
		close(inSecondRound)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	c := llm.NewClient()
	c.Register(first)
	crashed, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	stop := hooks.NewRunner(nil, "")
	stop.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: `printf '%s' '{"decision":"block","reason":"keep going"}'`, Timeout: 5})
	crashed.hookRunner = stop
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-crashed",
		Input:            []appwire.InputItem{{Type: "text", Text: "merge it?"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _, _, _ = crashed.ProcessClientMutationStart(ctx, nil) }()
	select {
	case <-inSecondRound:
	case <-ctx.Done():
		t.Fatal("the first attempt never reached its second round")
	}
	// The crash image: the state directory as the dying process left it.
	crashDir := filepath.Join(t.TempDir(), "crashed")
	copyCrashImage(t, dir, crashDir)
	cancel()
	crashed.Close()

	// The restarted process reruns the input; the rerun fails before
	// accepting any communicate.
	failing := newSessionScriptAdapter("openai")
	failing.otherwise = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, errors.New("provider unavailable")
	}
	rerun := restoreReopenSession(t, crashDir, crashed.ID(), failing)
	runCtx, runCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer runCancel()
	if _, ran, _ := rerun.ProcessClientMutationStart(runCtx, nil); !ran {
		t.Fatal("the restored process did not rerun the crashed input")
	}
	if got := rerun.State(); got != SessionIdle {
		t.Fatalf("live state after the failed rerun = %q, want idle", got)
	}
	reopened := slices.ContainsFunc(transcriptTurnsOf(t, rerun), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnReopen && turn.TurnID == started.Turn.ID
	})
	if !reopened {
		t.Fatal("the rerun recorded no reopen marker for the crashed turn")
	}
	rerun.Close()

	again := restoreReopenSession(t, crashDir, crashed.ID(), newSessionScriptAdapter("openai"))
	if got := again.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want idle: the latest attempt accepted no communicate", got)
	}
}

// A call cut off with its process has no result in the transcript, and the
// rerun of its turn goes on to other rounds. The person and the model must
// keep the same account of it, then and after every later restart: the history
// clients read says interrupted, and every model request answers the call with
// a failure.
func TestACallCutOffByACrashStaysInterruptedAfterItsTurnRunsAgain(t *testing.T) {
	t.Parallel()
	const callID = "cut-off-call"
	dir := t.TempDir()
	toolRunning := make(chan struct{})
	releaseTool := make(chan struct{})
	first := newSessionScriptAdapter("openai")
	first.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 {
			// The session namer, not the turn.
			return llm.Response{Message: llm.Assistant("a name")}, nil
		}
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: callID, Name: "hold", Arguments: []byte(`{}`), Type: "function"}), nil
	}
	c := llm.NewClient()
	c.Register(first)
	crashed, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := crashed.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "hold", Description: "holds its call open", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			close(toolRunning)
			<-releaseTool
			return "too late", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-cut-off",
		Input:            []appwire.InputItem{{Type: "text", Text: "run the tool"}},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _, _, _ = crashed.ProcessClientMutationStart(ctx, nil) }()
	select {
	case <-toolRunning:
	case <-ctx.Done():
		t.Fatal("the tool never ran")
	}
	// The crash image: the state directory as the dying process left it.
	crashDir := filepath.Join(t.TempDir(), "crashed")
	copyCrashImage(t, dir, crashDir)
	cancel()
	close(releaseTool)
	crashed.Close()

	for i, accept := range []string{"", "cm-after-a-later-restart"} {
		var requests [][]llm.Message
		answering := newSessionScriptAdapter("openai")
		answering.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
			if len(req.Tools) == 0 {
				return llm.Response{Message: llm.Assistant("a name")}, nil
			}
			requests = append(requests, slices.Clone(req.Messages))
			return agenttest.CommunicateResponse(true, "done"), nil
		}
		restored := restoreReopenSession(t, crashDir, crashed.ID(), answering)
		if accept != "" {
			if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: accept,
				Input:            []appwire.InputItem{{Type: "text", Text: "go on"}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, ran, err := restored.ProcessClientMutationStart(context.Background(), nil); !ran || err != nil {
			t.Fatalf("restart %d ran = %v, %v, want its turn run", i+1, ran, err)
		}
		restored.Close()

		if len(requests) == 0 {
			t.Fatalf("restart %d made no model request", i+1)
		}
		for _, messages := range requests {
			answers := 0
			for _, message := range messages {
				for _, part := range message.Content {
					if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
						answers++
						if !part.ToolResult.IsError {
							t.Errorf("restart %d told the model the cut-off call succeeded: %+v", i+1, part.ToolResult)
						}
					}
				}
			}
			if answers != 1 {
				t.Errorf("restart %d answered the cut-off call %d times in a model request, want once", i+1, answers)
			}
		}
		var statuses []string
		for _, item := range indexedItems(t, crashDir, crashed.ID()) {
			if item.CallID == callID {
				statuses = append(statuses, item.Status)
			}
		}
		if !slices.Equal(statuses, []string{appwire.TurnStatusInterrupted}) {
			t.Errorf("after restart %d clients read the cut-off call as %v, want one interrupted", i+1, statuses)
		}
	}
}

// A turn that runs again records the results its cut-off round misses, for
// every tool. Wherever the daemon dies while the turn runs again, the next one
// ends up in the same place: one result for each call, in the transcript and in
// every model request, and a call cut off once reads interrupted from then on.
func TestAReopenedTurnRecordsTheResultsItsCrashCutOff(t *testing.T) {
	const more, end = schema.CommunicateNextSendAndContinue, schema.CommunicateNextSendAndEndTurn
	shell := func(id string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "shell", Arguments: []byte(`{"command":"true"}`), Type: "function"}
	}
	for name, tc := range map[string]struct {
		round     []llm.ToolCallData
		cut       func(schema.Turn) bool
		delivered map[string]bool
		unknown   []string
	}{
		"a command": {
			round: []llm.ToolCallData{shell("c1")}, cut: recordedKind(schema.TurnAssistant),
			unknown: []string{"c1"},
		},
		"an answer not yet delivered": {
			round: []llm.ToolCallData{sayCall("c1", "the answer", end)}, cut: recordedKind(schema.TurnAssistant),
			unknown: []string{"c1"},
		},
		"a command beside a delivered message": {
			round: []llm.ToolCallData{sayCall("c1", "working on it", more), shell("c2")}, cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, unknown: []string{"c2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			image := crashImageAt(t, s, tc.cut)
			adapter.Script(toolRound(tc.round...))
			acceptStart(t, s, "cm-cut-off")
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID()
			s.Close()

			// finish restores a crash image and runs its turn to the end, over
			// one more round than the answer. It returns an image of the state
			// after each entry it recorded.
			finish := func(t *testing.T, image string, crashAgain bool) (images []string) {
				t.Helper()
				finishing := newSessionScriptAdapter("openai")
				finishing.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
					if len(req.Tools) == 0 {
						return llm.Response{Message: llm.Assistant("a name")}, nil
					}
					calls := requireOneAnswerPerCall(t, req.Messages)
					next := end
					if calls == len(tc.round) {
						next = more
					}
					return agenttest.ToolCallResponse(sayCall(fmt.Sprintf("c%d", calls+1), "a message", next)), nil
				}
				restored := restoreReopenSession(t, image, id, finishing)
				if crashAgain {
					dir := t.TempDir()
					restored.SetTranscriptRecordedFunc(func(transcript.Record) {
						images = append(images, filepath.Join(dir, fmt.Sprintf("after-%d", len(images)+1)))
						copyCrashImage(t, restored.stateDir, images[len(images)-1])
					})
				}
				if err := runAcceptedInput(restored); err != nil {
					t.Fatal(err)
				}
				turns := transcriptTurnsOf(t, restored)
				restored.Close()

				requireToolOutcomes(t, turns, tc.delivered, tc.unknown)
				messages := make([]llm.Message, 0, len(turns))
				for _, turn := range turns {
					messages = append(messages, turn.Message)
				}
				requireOneAnswerPerCall(t, messages)
				if got := completionsOf(turns, firstInputTurn(t, turns)); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnCompleted}) {
					t.Errorf("completions of the cut-off turn = %v, want one completed", got)
				}
				for _, item := range indexedItems(t, image, id) {
					if item.ToolName == "shell" && item.Status != appwire.TurnStatusInterrupted {
						t.Errorf("clients read the cut-off command as %q, want interrupted", item.Status)
					}
				}
				return images
			}
			images := finish(t, image, true)
			if len(images) == 0 {
				t.Fatal("the turn recorded nothing when it ran again")
			}
			for i, image := range images {
				t.Run(fmt.Sprintf("dies again after entry %d", i+1), func(t *testing.T) { finish(t, image, false) })
			}
		})
	}
}

// requireOneAnswerPerCall checks that messages hold exactly one result for each
// tool call in them, and returns the number of calls.
func requireOneAnswerPerCall(t *testing.T, messages []llm.Message) int {
	t.Helper()
	calls, answers := []string{}, map[string]int{}
	for _, message := range messages {
		for _, call := range conversation.AssistantToolCalls(message) {
			calls = append(calls, call.ID)
		}
		for _, part := range message.Content {
			if part.ToolResult != nil {
				answers[part.ToolResult.ToolCallID]++
			}
		}
	}
	for _, id := range calls {
		if answers[id] != 1 {
			t.Errorf("call %s has %d results, want one", id, answers[id])
		}
	}
	return len(calls)
}

// indexedItems reads the newest items of a saved session through the
// transcript index, the way a history read does.
func indexedItems(t *testing.T, stateDir, id string) []appwire.ThreadItem {
	t.Helper()
	index, err := transcriptindex.Open(schema.SessionTranscriptPath(stateDir, id), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	window, err := index.Latest(appwire.TranscriptItemPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]appwire.ThreadItem, 0, len(window.Candidates))
	for _, candidate := range window.Candidates {
		items = append(items, candidate.Item)
	}
	return items
}

func restoreReopenSession(t *testing.T, dir, id string, adapter *sessionScriptAdapter) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &llm.RetryPolicy{MaxRetries: 0},
		LLMSleep:       func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func newBudgetSession(
	t *testing.T,
	cfg SessionConfig,
	responder func(llm.Request) llm.Response,
) (*Session, *agenttest.ScriptedAdapter, *llm.Client) {
	t.Helper()
	if responder == nil {
		responder = func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "done")
		}
	}
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: responder}
	client := llm.NewClient()
	client.Register(adapter)
	cfg.clock = agenttest.NewFakeClock()
	cfg.testOnly.skipGitSnapshot = true
	cfg.testOnly.minimalSystemPrompt = true
	cfg.testOnly.noSyncJobStore = true
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		cfg,
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter, client
}

func restoreBudgetSession(
	t *testing.T,
	client *llm.Client,
	meta schema.SessionMeta,
	stateDir string,
) *Session {
	t.Helper()
	restoreCfg := RestoreSessionConfig{
		StateDir: stateDir,
		clock:    agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	}
	return restoreSession(
		t,
		stateDir,
		meta,
		withRestoreClient(client),
		withRestoreProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
		withRestoreConfig(restoreCfg),
	)
}

func budgetHistory(sess *Session) []schema.Turn {
	sess.mu.Lock()
	turns := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	// A turn past the preserve tail carries a stub between turns, so the budget
	// assertions read the history hydrated.
	return sess.hydration.HydrateTurnsBestEffort(sess.TranscriptPath(), sess.stateDir, turns)
}

func countBudgetSteering(history []schema.Turn, text string) int {
	count := 0
	for _, turn := range history {
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == text {
			count++
		}
	}
	return count
}

func expectedBudgetWarning(t *testing.T, maxTurns, turns int, child bool) string {
	t.Helper()
	text, ok := turn.TurnBudgetWarning(maxTurns, turns, child)
	if !ok {
		t.Fatalf("TurnBudgetWarning(%d, %d, %t) expected a warning", maxTurns, turns, child)
	}
	return text
}

func requestHasExactUserMessage(req llm.Request, text string) bool {
	for _, message := range req.Messages {
		if message.Role == llm.RoleUser && message.Text() == text {
			return true
		}
	}
	return false
}

func requireBudgetExhaustion(
	t *testing.T,
	err error,
	wantBudget exhaustedBudget,
	wantLimit int,
	wantResumable bool,
) *budgetExhaustionError {
	t.Helper()
	var exhausted *budgetExhaustionError
	if !errors.As(err, &exhausted) {
		t.Fatalf("error = %v, want budgetExhaustionError", err)
	}
	if exhausted.Budget != wantBudget || exhausted.Limit != wantLimit || exhausted.Resumable != wantResumable {
		t.Fatalf(
			"budget exhaustion = %+v, want budget=%q limit=%d resumable=%t",
			exhausted,
			wantBudget,
			wantLimit,
			wantResumable,
		)
	}
	wantReason := "tool_round_budget_exhausted"
	switch wantBudget {
	case exhaustedBudgetTurns:
		wantReason = "turn_budget_exhausted"
	case exhaustedBudgetServerContinuations:
		wantReason = "server_continuation_budget_exhausted"
	}
	if got := exhausted.reason(); got != wantReason {
		t.Fatalf("budget exhaustion reason = %q, want %q", got, wantReason)
	}
	if got, want := exhausted.Error(), fmt.Sprintf("%s exhausted at limit %d", wantBudget, wantLimit); got != want {
		t.Fatalf("budget exhaustion error = %q, want %q", got, want)
	}
	return exhausted
}

func requireGoalBudgetStateUnchanged(t *testing.T, before, after goal.Snapshot) {
	t.Helper()
	if after.Objective != before.Objective ||
		after.Status != before.Status ||
		after.Iterations != before.Iterations ||
		after.NoProgressStreak != before.NoProgressStreak ||
		after.StopReason != before.StopReason {
		t.Fatalf("goal after budget exhaustion = %+v, want unchanged from %+v", after, before)
	}
}

func nonterminalBudgetResponse(callID, text string) llm.Response {
	resp := agenttest.CommunicateResponse(false, text)
	resp.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: text}}, resp.Message.Content...)
	resp.Message.Content[len(resp.Message.Content)-1].ToolCall.ID = callID
	return resp
}

func TestSession_TurnBudgetWarningAtFiveRemainingOnceAndDoesNotConsumeTurn(t *testing.T) {
	t.Parallel()
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxTurns: 7}, nil)

	for _, input := range []string{"first", "second"} {
		if _, err := sess.ProcessInput(context.Background(), input, nil); err != nil {
			t.Fatalf("ProcessInput(%q): %v", input, err)
		}
	}
	sess.mu.Lock()
	acceptedBefore := sess.turns
	sess.mu.Unlock()
	if acceptedBefore != 2 {
		t.Fatalf("accepted turns before threshold input = %d, want 2", acceptedBefore)
	}

	if _, err := sess.ProcessInput(context.Background(), "third", nil); err != nil {
		t.Fatalf("threshold ProcessInput: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("model requests = %d, want 3", len(requests))
	}
	rootWarning := expectedBudgetWarning(t, 7, acceptedBefore, false)
	if !requestHasExactUserMessage(requests[2], rootWarning) {
		t.Fatalf("threshold request missing root warning user message: %+v", requests[2].Messages)
	}
	if got := countBudgetSteering(budgetHistory(sess), rootWarning); got != 1 {
		t.Fatalf("root warning count = %d, want 1", got)
	}
	sess.mu.Lock()
	acceptedAfter := sess.turns
	sess.mu.Unlock()
	if acceptedAfter != acceptedBefore+1 {
		t.Fatalf("accepted turns = %d, want %d; warning consumed a turn", acceptedAfter, acceptedBefore+1)
	}
}

func TestSession_TurnBudgetWarningAfterThresholdOnNextAcceptedTurn(t *testing.T) {
	t.Parallel()
	_, adapter, client := newBudgetSession(t, SessionConfig{}, nil)
	meta := schema.SessionMeta{
		ID:                 "01KBUDGETAFTERTHRESHOLD",
		ProfileID:          "openai",
		Model:              "gpt-5.2",
		Config:             (SessionConfig{MaxTurns: 7}).toSnapshot(),
		AcceptedInputTurns: 4,
	}
	sess := restoreBudgetSession(t, client, meta, "")

	if _, err := sess.ProcessInput(context.Background(), "next accepted", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("model requests = %d, want 1", len(requests))
	}
	rootWarning := expectedBudgetWarning(t, 7, 4, false)
	if !requestHasExactUserMessage(requests[0], rootWarning) {
		t.Fatalf("post-threshold request missing root warning user message: %+v", requests[0].Messages)
	}
	if got := countBudgetSteering(budgetHistory(sess), rootWarning); got != 1 {
		t.Fatalf("root warning count = %d, want 1", got)
	}
	sess.mu.Lock()
	acceptedAfter := sess.turns
	sess.mu.Unlock()
	if acceptedAfter != 5 {
		t.Fatalf("restored accepted turns after input = %d, want 5", acceptedAfter)
	}
}

func TestSession_TurnBudgetWarningRestoresWithoutDuplication(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess, adapter, client := newBudgetSession(t, SessionConfig{MaxTurns: 7, StateDir: stateDir}, nil)
	for _, input := range []string{"first", "second", "third"} {
		if _, err := sess.ProcessInput(context.Background(), input, nil); err != nil {
			t.Fatalf("ProcessInput(%q): %v", input, err)
		}
	}
	rootWarning := expectedBudgetWarning(t, 7, 2, false)
	if got := countBudgetSteering(budgetHistory(sess), rootWarning); got != 1 {
		t.Fatalf("pre-restore root warning count = %d, want 1", got)
	}
	meta := sess.Meta()
	if meta.AcceptedInputTurns != 3 || !meta.TurnBudgetWarningEmitted {
		t.Fatalf("warning metadata = accepted:%d emitted:%t, want accepted:3 emitted:true", meta.AcceptedInputTurns, meta.TurnBudgetWarningEmitted)
	}
	meta.TurnBudgetWarningEmitted = false
	sess.Close()

	restored := restoreBudgetSession(t, client, meta, stateDir)
	if _, err := restored.ProcessInput(context.Background(), "after restore", nil); err != nil {
		t.Fatalf("restored ProcessInput: %v", err)
	}
	if got := countBudgetSteering(budgetHistory(restored), rootWarning); got != 1 {
		t.Fatalf("restored root warning count = %d, want 1", got)
	}
	restored.mu.Lock()
	acceptedAfterRestore := restored.turns
	restored.mu.Unlock()
	if acceptedAfterRestore != 4 {
		t.Fatalf("accepted turns after transcript restore = %d, want 4", acceptedAfterRestore)
	}
	if got := len(adapter.Requests()); got != 4 {
		t.Fatalf("model requests across restore = %d, want 4", got)
	}
}

func TestSession_TurnBudgetWarningRootAndChildWording(t *testing.T) {
	t.Parallel()
	t.Run("root", func(t *testing.T) {
		rootWarning := expectedBudgetWarning(t, 5, 0, false)
		childWarning := expectedBudgetWarning(t, 5, 0, true)
		sess, _, _ := newBudgetSession(t, SessionConfig{MaxTurns: 5}, nil)
		if _, err := sess.ProcessInput(context.Background(), "root input", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		history := budgetHistory(sess)
		if got := countBudgetSteering(history, rootWarning); got != 1 {
			t.Fatalf("root warning count = %d, want 1", got)
		}
		if got := countBudgetSteering(history, childWarning); got != 0 {
			t.Fatalf("child warning count in root = %d, want 0", got)
		}
	})

	t.Run("spawned child", func(t *testing.T) {
		rootWarning := expectedBudgetWarning(t, 5, 0, false)
		childWarning := expectedBudgetWarning(t, 5, 0, true)
		cfg := SessionConfig{MaxTurns: 5}
		cfg.spawn.parentSessionID = "parent-session"
		sess, _, _ := newBudgetSession(t, cfg, nil)
		if _, err := sess.ProcessInput(context.Background(), "child input", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		history := budgetHistory(sess)
		if got := countBudgetSteering(history, childWarning); got != 1 {
			t.Fatalf("child warning count = %d, want 1", got)
		}
		if got := countBudgetSteering(history, rootWarning); got != 0 {
			t.Fatalf("root warning count in child = %d, want 0", got)
		}
	})

	t.Run("restored child", func(t *testing.T) {
		rootWarning := expectedBudgetWarning(t, 5, 0, false)
		childWarning := expectedBudgetWarning(t, 5, 0, true)
		_, _, client := newBudgetSession(t, SessionConfig{}, nil)
		meta := schema.SessionMeta{
			ID:         "01KBUDGETRESTOREDCHILD00",
			ProfileID:  "openai",
			Model:      "gpt-5.2",
			Config:     (SessionConfig{MaxTurns: 5}).toSnapshot(),
			IsSubagent: true,
		}
		sess := restoreBudgetSession(t, client, meta, "")
		if _, err := sess.ProcessInput(context.Background(), "restored child input", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		history := budgetHistory(sess)
		if got := countBudgetSteering(history, childWarning); got != 1 {
			t.Fatalf("restored child warning count = %d, want 1", got)
		}
		if got := countBudgetSteering(history, rootWarning); got != 0 {
			t.Fatalf("root warning count in restored child = %d, want 0", got)
		}
	})
}

func TestSession_UnlimitedNeverWarns(t *testing.T) {
	t.Parallel()
	sess, _, _ := newBudgetSession(t, SessionConfig{MaxTurns: 0}, nil)
	for i := range 8 {
		if _, err := sess.ProcessInput(context.Background(), fmt.Sprintf("input %d", i), nil); err != nil {
			t.Fatalf("ProcessInput(%d): %v", i, err)
		}
	}
	history := budgetHistory(sess)
	for _, turn := range history {
		if turn.Kind == schema.TurnSteering {
			t.Fatalf("unlimited session recorded steering: %+v", turn)
		}
	}
	sess.mu.Lock()
	accepted := sess.turns
	sess.mu.Unlock()
	if accepted != 8 {
		t.Fatalf("accepted turns = %d, want 8", accepted)
	}
}

func TestSession_BudgetExhaustionLeavesActiveGoalUnchanged(t *testing.T) {
	t.Parallel()
	t.Run("lifetime turns", func(t *testing.T) {
		sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxTurns: 1}, nil)
		sess.mu.Lock()
		sess.turns = 1
		sess.mu.Unlock()
		store := sess.getOrCreateGoalStore()
		store.Set("ship it", sess.sclock().Now())
		before, ok := store.Snapshot()
		if !ok {
			t.Fatal("goal snapshot missing before exhaustion")
		}

		out, err := sess.processInputKindWithProvenance(context.Background(), "over budget", nil, EntryUserInput, nil)
		if out != "" {
			t.Fatalf("lifetime exhaustion output = %q, want empty", out)
		}
		requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
		if got := len(adapter.Requests()); got != 0 {
			t.Fatalf("model requests = %d, want 0", got)
		}
		after, ok := store.Snapshot()
		if !ok {
			t.Fatal("goal snapshot missing after exhaustion")
		}
		requireGoalBudgetStateUnchanged(t, before, after)
	})

	t.Run("tool rounds", func(t *testing.T) {
		calls := 0
		responder := func(llm.Request) llm.Response {
			calls++
			return nonterminalBudgetResponse(fmt.Sprintf("tool-budget-%d", calls), "partial tool-round output")
		}
		sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 1}, responder)
		store := sess.getOrCreateGoalStore()
		store.Set("ship it", sess.sclock().Now())
		before, ok := store.Snapshot()
		if !ok {
			t.Fatal("goal snapshot missing before exhaustion")
		}

		out, err := sess.processInputKindWithProvenance(context.Background(), "use tools", nil, EntryUserInput, nil)
		if out != "partial tool-round output" {
			t.Fatalf("tool-round exhaustion output = %q, want partial output", out)
		}
		requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 1, true)
		if got := len(adapter.Requests()); got != 1 {
			t.Fatalf("model requests = %d, want 1", got)
		}
		after, ok := store.Snapshot()
		if !ok {
			t.Fatal("goal snapshot missing after exhaustion")
		}
		requireGoalBudgetStateUnchanged(t, before, after)
	})
}

func TestSession_ToolRoundBudgetExhaustionEndsInputWithTurnFailed(t *testing.T) {
	t.Parallel()
	calls := 0
	responder := func(llm.Request) llm.Response {
		calls++
		return nonterminalBudgetResponse(fmt.Sprintf("tool-end-%d", calls), "partial tool-round output")
	}
	sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 1}, responder)
	collect := drainEvents(sess)
	t.Cleanup(sess.Close)

	_, err := sess.ProcessInput(context.Background(), "use tools", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 1, true)
	sess.Close()
	seen := collect()

	var reasons []string
	for _, ev := range seen {
		if d, ok := ev.Data.(events.SessionEndData); ok && d.State != string(SessionClosed) {
			reasons = append(reasons, d.Reason)
		}
	}
	if len(reasons) != 1 || reasons[0] != "turn_failed" {
		t.Fatalf("input-boundary SessionEnd reasons = %q, want exactly [turn_failed]", reasons)
	}
}

func TestSession_GoalRoundCapExitIsNotToolBudgetExhaustion(t *testing.T) {
	t.Parallel()
	for _, configured := range []int{-1, goal.GoalTurnMaxRounds, 200} {
		t.Run(fmt.Sprintf("configured_%d", configured), func(t *testing.T) {
			calls := 0
			lastPartial := ""
			responder := func(llm.Request) llm.Response {
				calls++
				lastPartial = fmt.Sprintf("partial round %d", calls)
				return nonterminalBudgetResponse(fmt.Sprintf("goal-round-%d", calls), lastPartial)
			}
			sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: configured, StateDir: t.TempDir()}, responder)
			collect := drainEventsLossless(sess)
			store := sess.getOrCreateGoalStore()
			store.Set("ship it", sess.sclock().Now())
			before, ok := store.Snapshot()
			if !ok {
				t.Fatal("goal snapshot missing before goal round cap")
			}

			out, progressed, err := sess.processOneInput(context.Background(), "continue", nil, EntryContinuation, nil)
			if err != nil {
				t.Fatalf("processOneInput error = %v, want nil", err)
			}
			if out != lastPartial || out == "" {
				t.Fatalf("partial output = %q, want final non-empty partial %q", out, lastPartial)
			}
			if progressed {
				t.Fatal("non-terminal communicate calls unexpectedly counted as mutating progress")
			}
			if got := len(adapter.Requests()); got != goal.GoalTurnMaxRounds {
				t.Fatalf("model requests = %d, want %d", got, goal.GoalTurnMaxRounds)
			}
			after, ok := store.Snapshot()
			if !ok || after.Status != goal.StatusActive {
				t.Fatalf("goal after round cap = %+v ok=%t, want active", after, ok)
			}
			requireGoalBudgetStateUnchanged(t, before, after)
			// The goal-controlled cut is a scheduling boundary, not a
			// worker stop: it reports no exhaustion diagnostics at all.
			sess.Close()
			if got := countTurnLimitEvents(collect()); got != 0 {
				t.Fatalf("turn-limit events on goal-controlled cut = %d, want 0", got)
			}
			if got := countTurnLimitNotices(t, sessionTranscriptPath(sess)); got != 0 {
				t.Fatalf("turn-limit notices on goal-controlled cut = %d, want 0", got)
			}
		})
	}
}

// countTurnLimitEvents counts TurnLimitData events in a drained event slice.
func countTurnLimitEvents(evs []events.SessionEvent) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind == events.EventTurnLimit {
			n++
		}
	}
	return n
}

// countTurnLimitNotices reads the attached transcript for recorded
// NoticeTurnLimit entries. It fails the test on a transcript read error.
func countTurnLimitNotices(t *testing.T, path string) int {
	t.Helper()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	n := 0
	for _, entry := range entries {
		if turn := entry.Turn; turn.Kind == schema.TurnNotice &&
			turn.Notice != nil && turn.Notice.Kind == schema.NoticeTurnLimit {
			n++
		}
	}
	return n
}

// TestGoalRoundCapHonorsSmallerLimit pins the real exhaustion the goal clamp
// must not swallow: a configured limit below GoalTurnMaxRounds still stops the
// continuation and reports the exhaustion once — one notice, one event.
func TestGoalRoundCapHonorsSmallerLimit(t *testing.T) {
	t.Parallel()
	configured := goal.GoalTurnMaxRounds - 1
	calls := 0
	responder := func(llm.Request) llm.Response {
		calls++
		return nonterminalBudgetResponse(fmt.Sprintf("small-cap-%d", calls), fmt.Sprintf("round %d", calls))
	}
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: configured, StateDir: t.TempDir()}, responder)
	collect := drainEventsLossless(sess)
	store := sess.getOrCreateGoalStore()
	store.Set("ship it", sess.sclock().Now())

	out, _, err := sess.processOneInput(context.Background(), "continue", nil, EntryContinuation, nil)
	if out == "" {
		t.Fatal("exhaustion output = empty, want the final partial")
	}
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, configured, true)
	if got := len(adapter.Requests()); got != configured {
		t.Fatalf("model requests = %d, want %d", got, configured)
	}
	sess.Close()
	if got := countTurnLimitEvents(collect()); got != 1 {
		t.Fatalf("turn-limit events = %d, want 1", got)
	}
	if got := countTurnLimitNotices(t, sessionTranscriptPath(sess)); got != 1 {
		t.Fatalf("turn-limit notices = %d, want 1", got)
	}
}

// TestGoalRoundCapWithoutActiveGoalStillReportsLimit pins that the silent
// round-cap cut belongs to a real goal scheduling cut: a supervision-style
// continuation with no active goal keeps the ordinary round-limit diagnostics
// — one notice, one event — and returns without a typed exhaustion error.
func TestGoalRoundCapWithoutActiveGoalStillReportsLimit(t *testing.T) {
	t.Parallel()
	configured := goal.GoalTurnMaxRounds
	calls := 0
	responder := func(llm.Request) llm.Response {
		calls++
		return nonterminalBudgetResponse(fmt.Sprintf("no-goal-%d", calls), fmt.Sprintf("round %d", calls))
	}
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: configured, StateDir: t.TempDir()}, responder)
	collect := drainEventsLossless(sess)

	out, _, err := sess.processOneInput(context.Background(), "continue", nil, EntryContinuation, nil)
	if out == "" {
		t.Fatal("exhaustion output = empty, want the final partial")
	}
	if err != nil {
		t.Fatalf("processOneInput error = %v, want nil", err)
	}
	if got := len(adapter.Requests()); got != configured {
		t.Fatalf("model requests = %d, want %d", got, configured)
	}
	sess.Close()
	if got := countTurnLimitEvents(collect()); got != 1 {
		t.Fatalf("turn-limit events = %d, want 1", got)
	}
	if got := countTurnLimitNotices(t, sessionTranscriptPath(sess)); got != 1 {
		t.Fatalf("turn-limit notices = %d, want 1", got)
	}
}

// pricedTurns returns n user turns of chars bytes each, so the char/4 fallback
// prices a known amount and a saved count is easy to tell apart from it.
func pricedTurns(n, chars int) []schema.Turn {
	turns := make([]schema.Turn, n)
	for i := range turns {
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", chars)))
	}
	return turns
}

// prepareRoundRequest builds one real model request and returns the resident
// history the round had when it was prepared: the prefix the provider's input
// count describes.
func prepareRoundRequest(t *testing.T, sess *Session) []schema.Turn {
	t.Helper()
	var timings events.RoundTimings
	if _, err := sess.prepareModelRequestWithError(context.Background(), 0, &timings); err != nil {
		t.Fatalf("prepare model request: %v", err)
	}
	return currentHistory(t, sess)
}

// meterWithNoSavedCount returns what a session that never recorded an input
// count reads over turns: the char/4 fallback.
func meterWithNoSavedCount(profile *provider.Profile, turns []schema.Turn) int {
	return contextmgr.NewManager(profile, nil, nil).EstimateUsage(turns, 0).Used
}

// TestRequestMeasurementAnchorsTheCountToTheDispatchedPrefix pins which history
// a live reply's input count belongs to: the prefix the request was prepared
// from, not whatever history holds when the reply settles. A turn accepted while
// the call is in flight was not part of the request, so the count must not claim
// to cover it — the reader prices it as a delta instead.
func TestRequestMeasurementAnchorsTheCountToTheDispatchedPrefix(t *testing.T) {
	sess := newSession(t)
	profile := sess.currentProfile()
	sess.mu.Lock()
	sess.history = pricedTurns(3, 40)
	sess.mu.Unlock()
	dispatched := prepareRoundRequest(t, sess)
	if len(dispatched) < 2 {
		t.Fatalf("fixture prepared a request over %d turns; the append proof needs a multi-turn prefix", len(dispatched))
	}

	appended := pricedTurns(2, 40)
	sess.mu.Lock()
	sess.history = append(sess.history, appended...)
	sess.mu.Unlock()

	sess.recordResponseUsage(llm.Response{Usage: llm.Usage{InputTokens: 600}}, llm.Request{}, profile)

	if got := sess.contextMgr.LastInputTokens(); got != 600 {
		t.Fatalf("LastInputTokens = %d, want 600: an ordinary append keeps the count", got)
	}
	want := 600 + meterWithNoSavedCount(profile, appended)
	if got := sess.contextMgr.EstimateUsage(currentHistory(t, sess), 0).Used; got != want {
		t.Fatalf("context meter after two turns landed mid-flight = %d, want %d (the saved count plus the appended delta): the count was anchored to the post-append history", got, want)
	}
}

// TestRequestMeasurementDropsTheCountWhenHistoryIsRewrittenInFlight pins the
// snapshot half of compaction safety: a fold or repair that rewrites history
// while the reply streams makes the pre-rewrite count describe a conversation
// that no longer exists. Pairing it with the rewritten prefix would make the
// context meter price the new history from an unrelated count.
func TestRequestMeasurementDropsTheCountWhenHistoryIsRewrittenInFlight(t *testing.T) {
	sess := newSession(t)
	profile := sess.currentProfile()
	sess.mu.Lock()
	sess.history = pricedTurns(4, 40)
	sess.mu.Unlock()
	dispatched := prepareRoundRequest(t, sess)
	if len(dispatched) < 2 {
		t.Fatalf("fixture prepared a request over %d turns; the rewrite proof needs a multi-turn prefix", len(dispatched))
	}

	// Rewrite an EARLIER turn in place and keep the measured boundary turn
	// where it is: the length and the prefix anchor both still hold, so only
	// the rewrite marker itself can tell the count no longer applies.
	rewritten := append([]schema.Turn{}, dispatched...)
	rewritten[0] = schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("y", 40)))
	sess.mu.Lock()
	sess.history = rewritten
	sess.bumpHistoryRevisionLocked()
	sess.mu.Unlock()

	sess.recordResponseUsage(llm.Response{Usage: llm.Usage{InputTokens: 600}}, llm.Request{}, profile)

	if got := sess.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("LastInputTokens = %d, want 0: a count measured before the rewrite must not be charged to the rewritten history", got)
	}
	if got, want := sess.contextMgr.EstimateUsage(rewritten, 0).Used, meterWithNoSavedCount(profile, rewritten); got != want {
		t.Fatalf("context meter after the rewrite = %d, want the %d a session with no saved count reads", got, want)
	}
}

// TestRequestMeasurementDropsTheCountWhenRequestOverheadChanges pins the other
// half of the request shape: a saved count covers the system prompt and tool
// definitions the request was built with. When either changes while the call is
// in flight, the count belongs to a smaller (or different) request and must not
// be charged to the shape the session will send next.
func TestRequestMeasurementDropsTheCountWhenRequestOverheadChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Session)
	}{
		{
			name: "system prompt",
			change: func(s *Session) {
				s.mu.Lock()
				s.cachedSystemPrompt += "\n\ncontext that joined mid-flight"
				s.mu.Unlock()
			},
		},
		{
			name: "tool definitions",
			change: func(s *Session) {
				s.registerTool("mid_flight_tool", "advertised while the reply streamed", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
					return nil, nil
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newSession(t)
			profile := sess.currentProfile()
			prepareRoundRequest(t, sess)
			tc.change(sess)

			sess.recordResponseUsage(llm.Response{Usage: llm.Usage{InputTokens: 600}}, llm.Request{}, profile)

			if got := sess.contextMgr.LastInputTokens(); got != 0 {
				t.Fatalf("LastInputTokens = %d, want 0: the count was measured against a different request shape than the session now sends", got)
			}
		})
	}
}

// TestRequestMeasurementDropsTheCountAfterAModelSwitch is the target half of
// the same rule: the count belongs to the model, instance, and protocol that
// produced it, so a switch during the call discards it.
func TestRequestMeasurementDropsTheCountAfterAModelSwitch(t *testing.T) {
	sess := newSession(t)
	profile := sess.currentProfile()
	prepareRoundRequest(t, sess)
	sess.contextMgr.SetProfile(NewOpenAIProfile("gpt-5.2-mini"))

	sess.recordResponseUsage(llm.Response{Usage: llm.Usage{InputTokens: 600}}, llm.Request{}, profile)

	if got := sess.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("LastInputTokens = %d, want 0: a count from another target was recorded", got)
	}
}

// lateCountStrategy runs a seam after the wrapped strategy's fold layers have
// returned. The compaction layer clears the saved count itself, so only a count
// recorded after that clear — a reply settling between the fold and its
// publication — is non-zero at publication time.
type lateCountStrategy struct {
	contextmgr.Strategy
	record func()
}

func (s lateCountStrategy) ManageContext(ctx context.Context, history *[]schema.Turn, sysPromptChars int, emitFn func(events.EventKind, events.EventData)) error {
	err := s.Strategy.ManageContext(ctx, history, sysPromptChars, emitFn)
	s.record()
	return err
}

// TestFoldPublicationClearsTheRecordedInputCount pins the publication half: a
// count that lands after the compaction layer finished describes the prefix the
// fold is about to replace, so the publication drops it. Recording the count
// before the fold instead would prove nothing — the compaction layer clears it
// first, so the publication's own clear would look redundant.
func TestFoldPublicationClearsTheRecordedInputCount(t *testing.T) {
	sess := compactAtSession(t, 0)
	preFoldLen := len(currentHistory(t, sess))
	// Pressure above the default 0.90 trigger, so the request-time fold really
	// rewrites history instead of publishing it unchanged.
	forcePressureAbove(t, sess, 0.91)
	settled := 0
	sess.strategy = lateCountStrategy{Strategy: sess.strategy, record: func() {
		if got := sess.contextMgr.LastInputTokens(); got != 0 {
			t.Errorf("compaction layer left the count at %d; the seam must record after the layer has cleared it", got)
		}
		sess.contextMgr.RecordInputTokens(900, preFoldLen, "")
		settled++
	}}

	var timings events.RoundTimings
	if _, err := sess.prepareModelRequestWithError(context.Background(), 1, &timings); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	folded := currentHistory(t, sess)
	if !hasCheckpoint(folded) {
		t.Fatal("fixture published no checkpoint, so no fold rewrote history")
	}
	if settled == 0 {
		t.Fatal("the request-time fold never ran the settle seam, so this proof is vacuous")
	}
	if got := sess.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("LastInputTokens after a fold that rewrote history = %d, want 0: a count that settled mid-fold outlived the publication", got)
	}
	profile := sess.currentProfile()
	if got, want := sess.contextMgr.EstimateUsage(folded, 0).Used, meterWithNoSavedCount(profile, folded); got != want {
		t.Fatalf("context meter after the fold = %d, want the %d a session with no saved count reads", got, want)
	}
}

// TestRequestMeasurementSurvivesAnUnchangedRequestTimeFold pins the guard: the
// default strategy folds before EVERY request, and a fold that finds nothing to
// fold still publishes the same history. Clearing the saved count there would
// wipe the provider's measurement before every request, so the full-history
// estimate and the pressure meter would fall back to char/4 each round.
func TestRequestMeasurementSurvivesAnUnchangedRequestTimeFold(t *testing.T) {
	sess := compactAtSession(t, 0)
	history := currentHistory(t, sess)
	sess.contextMgr.RecordInputTokens(900, len(history), "")

	var timings events.RoundTimings
	prepared, err := sess.prepareModelRequestWithError(context.Background(), 1, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	presented := currentHistory(t, sess)
	if hasCheckpoint(presented) || !reflect.DeepEqual(history, presented) {
		t.Fatalf("fixture rewrote history (checkpoint=%v), so the unchanged-publication proof is vacuous", hasCheckpoint(presented))
	}
	if got := sess.contextMgr.LastInputTokens(); got != 900 {
		t.Fatalf("LastInputTokens after an unchanged request-time fold = %d, want the saved 900", got)
	}
	if got := req.FullHistoryInputTokensEstimate; got < 900 {
		t.Fatalf("FullHistoryInputTokensEstimate = %d, want at least the saved 900: the count was wiped before the request was built", got)
	}
}

// TestRequestMeasurementRecordsLiveTurns drives the whole pipeline twice: each
// round's count is recorded against the prefix it dispatched, so the reply the
// round appended afterwards is priced on top of it, and the persisted meta names
// that prefix rather than the post-reply history.
func TestRequestMeasurementRecordsLiveTurns(t *testing.T) {
	sess := newSession(t, withStateDir(t.TempDir()), withSteps(
		func(llm.Request) llm.Response {
			resp := agenttest.FinalResponse("first reply")
			resp.Usage.InputTokens = 600
			return resp
		},
		func(llm.Request) llm.Response {
			resp := agenttest.FinalResponse("second reply")
			resp.Usage.InputTokens = 5000
			return resp
		},
	))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, want := range []int{600, 5000} {
		if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if got := sess.contextMgr.LastInputTokens(); got != want {
			t.Fatalf("LastInputTokens = %d, want %d", got, want)
		}
		resident := currentHistory(t, sess)
		if got := sess.contextMgr.EstimateUsage(resident, 0).Used; got <= want {
			t.Fatalf("context meter = %d, want more than the saved %d: the reply appended after the dispatched prefix was not priced", got, want)
		}
	}

	resident := currentHistory(t, sess)
	meta := sess.Meta()
	if meta.LastInputTokens != 5000 {
		t.Fatalf("meta LastInputTokens = %d, want 5000", meta.LastInputTokens)
	}
	if meta.LastInputMeasuredLen == nil {
		t.Fatal("meta persisted no measured length")
	}
	if *meta.LastInputMeasuredLen >= len(resident) {
		t.Fatalf("meta LastInputMeasuredLen = %d over a %d-turn history: the persisted prefix covers the reply appended after dispatch", *meta.LastInputMeasuredLen, len(resident))
	}
	if meta.LastInputAnchor == "" {
		t.Fatal("meta persisted no prefix anchor")
	}
}

// capturedMeasurementLen reports the prefix length the round captured for its
// reply's input count: the turns the provider is about to see. It settles a
// copy of the round's measurement against a history with one appended turn,
// so an actual capture reports the dispatched prefix while no capture would
// succeed at the resident length.
func capturedMeasurementLen(t *testing.T, sess *Session) int {
	t.Helper()
	sess.mu.Lock()
	measurement := sess.requestMeasurement
	resident := append([]schema.Turn{}, sess.history...)
	revision := sess.historyRevision
	systemPrompt := sess.cachedSystemPrompt
	toolDefsGen := sess.toolAdvert.Generation
	sess.mu.Unlock()
	resident = append(resident, schema.NewTurn(schema.TurnUserInput, llm.User("turn appended after measurement")))
	length, _, ok := measurement.Settle(resident, revision, systemPrompt, toolDefsGen)
	if !ok {
		t.Fatal("the round captured no request measurement")
	}
	if length == len(resident) {
		t.Fatal("settlement measured the resident history; the round captured no request measurement")
	}
	return length
}

// TestRequestMeasurementFollowsTheDelegateSnapshot pins the delegate half of the
// advance: a leased round projects the controller's own later snapshot, which
// can hold a turn that landed after the round's history copy. The reply's count
// covers that turn, so the saved prefix must move up with the request. Left on
// the pre-snapshot length, the reader prices the turn a second time as a delta.
func TestRequestMeasurementFollowsTheDelegateSnapshot(t *testing.T) {
	runtime := newSession(t, withStateDir(t.TempDir()))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_measurement", "")
	lease := delegateLease{delegateID: "dlg_measurement", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	// Land a turn after the round's history copy and before the controller's
	// snapshot, so the projected request presents a turn the round copy lacks.
	// No skill obligation is pending, so no rebuild runs: this exercise isolates
	// the delegate-snapshot advance from the skill-rebuild one.
	const marker = "turn appended after the round history copy"
	var once sync.Once
	updateSessionTestConfig(runtime, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			once.Do(func() {
				runtime.appendTurn(schema.TurnUserInput, llm.User(marker))
			})
		}
	})

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	source := prepared.fallbackSource
	if got := countMessageText(runtime.requestMessages(prepared.systemPrompt, replay.Expand(source.turns, source.scope)), marker); got != 1 {
		t.Fatalf("the projected request presents the between-snapshots turn %d times, want 1: the fixture never exercised the delegate snapshot", got)
	}
	if got, want := capturedMeasurementLen(t, runtime), len(source.turns); got != want {
		t.Fatalf("saved measured length = %d, want the %d-turn prefix the request presents: the count stayed on the pre-snapshot prefix", got, want)
	}
}

// TestRequestMeasurementFollowsASkillRebuild pins the rebuild half of the
// advance: a skill reload notification appended after the request was built
// joins the rebuilt request, so the saved prefix must move up with it.
func TestRequestMeasurementFollowsASkillRebuild(t *testing.T) {
	sess := newSession(t, withStateDir(t.TempDir()))
	// An obligation whose identity the session cannot follow appends a typed
	// failure notification and rebuilds the request around it.
	sess.mu.Lock()
	sess.skills.Lifecycle().Obligations = append(sess.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-measurement-rebuild",
		Route:        "model_tool",
	})
	sess.skills.Lifecycle().Revision++
	sess.mu.Unlock()

	var timings events.RoundTimings
	prepared, err := sess.prepareModelRequestWithError(context.Background(), 1, &timings)
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	source := prepared.fallbackSource
	carried := false
	for _, turn := range source.turns {
		if turn.SkillState == nil {
			continue
		}
		for _, outcome := range turn.SkillState.Outcomes {
			if outcome.InvocationID == "inv-measurement-rebuild" && outcome.Status == "failed" {
				carried = true
			}
		}
	}
	if !carried {
		t.Fatal("the rebuilt request carries no failed outcome for inv-measurement-rebuild: the rebuild never ran, so this proof is vacuous")
	}
	if got, want := capturedMeasurementLen(t, sess), len(source.turns); got != want {
		t.Fatalf("saved measured length = %d, want the %d-turn prefix the rebuilt request presents: the count stayed on the pre-rebuild prefix", got, want)
	}
}

// A provider's per-item usage attribution is large, and only the ATIF export
// reads it, so a session records it exactly when the session itself exports.
func TestUsageAttributionIsRecordedOnlyByAnExportingSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		export bool
	}{
		{name: "no export"},
		{name: "ATIF export", export: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var rawUsages []map[string]any
			withUsage := func(calls llm.ToolCallData) sessionStep {
				return func(context.Context, llm.Request) (llm.Response, error) {
					raw := map[string]any{
						"input_tokens": float64(7),
						"attribution":  map[string]any{"items": map[string]any{"item-1": float64(7)}},
					}
					mu.Lock()
					defer mu.Unlock()
					rawUsages = append(rawUsages, raw)
					resp := agenttest.ToolCallResponse(calls)
					resp.Usage = llm.Usage{InputTokens: 7, TotalTokens: 7, Raw: raw}
					return resp, nil
				}
			}
			// The root's first call delegates; every other call, the
			// delegate's included, answers.
			cfgSessionID := identifier.MustNewSessionID()
			adapter := newSessionScriptAdapter("openai").script(cfgSessionID, withUsage(llm.ToolCallData{
				ID: "delegate_call", Name: "delegate", Type: "function",
				Arguments: []byte(`{"prompt":"look around"}`),
			}))
			adapter.otherwise = withUsage(communicateCall("c1", "done"))
			client := llm.NewClient()
			client.Register(adapter)
			stateDir := t.TempDir()
			cfg := SessionConfig{
				MaxSubagentDepth: 1,
				StateDir:         stateDir,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			cfg.spawn.sessionID = cfgSessionID
			exportPath := filepath.Join(t.TempDir(), "trajectory.json")
			if tc.export {
				cfg.ExportATIFPath = exportPath
			}
			sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
				execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(sess.Close)
			if _, err := sess.ProcessInput(tripwireCtx(t), "delegate a look around", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if _, err := sess.DrainJobTree(tripwireCtx(t)); err != nil {
				t.Fatalf("DrainJobTree: %v", err)
			}
			sess.Close()

			paths, err := filepath.Glob(filepath.Join(stateDir, "sessions", "*.transcript.jsonl"))
			if err != nil || len(paths) != 2 {
				t.Fatalf("transcripts = %v (err %v), want the root's and the delegate's", paths, err)
			}
			for _, path := range paths {
				isRoot := path == schema.SessionTranscriptPath(stateDir, sess.ID())
				raws := assistantRawUsages(t, path)
				if len(raws) == 0 {
					t.Fatalf("root=%v: no recorded raw usage", isRoot)
				}
				for _, raw := range raws {
					if _, ok := raw["input_tokens"]; !ok {
						t.Errorf("root=%v: raw usage lost its other fields: %v", isRoot, raw)
					}
					if _, ok := raw["attribution"]; ok != (isRoot && tc.export) {
						t.Errorf("root=%v: attribution recorded = %v, want %v", isRoot, ok, isRoot && tc.export)
					}
				}
			}
			for _, raw := range rawUsages {
				if _, ok := raw["attribution"]; !ok {
					t.Error("recording mutated the provider response's raw usage")
				}
			}
			if !tc.export {
				return
			}
			exported := 0
			for _, step := range readExportedATIF(t, exportPath).Steps {
				if step.Metrics == nil {
					continue
				}
				if raw, ok := step.Metrics.Extra["raw_usage"].(map[string]any); ok && raw["attribution"] != nil {
					exported++
				}
			}
			if exported == 0 {
				t.Error("export carries no usage attribution")
			}
		})
	}
}

// assistantRawUsages returns the raw usage of each assistant entry that has any.
func assistantRawUsages(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var raws []map[string]any
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant && len(entry.Turn.Usage.Raw) > 0 {
			raws = append(raws, entry.Turn.Usage.Raw)
		}
	}
	return raws
}

// A compaction re-appends the retained tail from the transcript's own entries.
// A run that does not export must not copy attribution an earlier run recorded.
func TestCompactionAfterResumeDoesNotCopyRecordedAttribution(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", slices.Repeat([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			resp := agenttest.ToolCallResponse(communicateCall("c1", "done"))
			resp.Usage = llm.Usage{Raw: map[string]any{"attribution": map[string]any{}, "input_tokens": float64(7)}}
			return resp
		},
	}, 8)...))
	client.Register(&agenttest.ScriptedAdapter{Provider: "compact-cheap", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}})
	stateDir := t.TempDir()
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "compact-cheap/model")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	only := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
	first, err := NewSession(client, profile, env, SessionConfig{
		StateDir:       stateDir,
		ExportATIFPath: filepath.Join(t.TempDir(), "trajectory.json"),
		testOnly:       only,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	for range 8 {
		if _, err := first.ProcessInput(tripwireCtx(t), "again", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
	}
	first.Close()
	path := schema.SessionTranscriptPath(stateDir, first.ID())
	recorded := assistantRawUsages(t, path)

	meta, err := schema.LoadSessionMeta(stateDir, first.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	resumed, err := RestoreSessionFromMetaWithConfig(client, profile, env, meta, RestoreSessionConfig{StateDir: stateDir, testOnly: only})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(resumed.Close)
	if err := resumed.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	after := assistantRawUsages(t, path)
	if len(after) <= len(recorded) {
		t.Fatalf("compaction re-appended no assistant turn (%d entries before, %d after)", len(recorded), len(after))
	}
	for _, raw := range after[len(recorded):] {
		if _, ok := raw["attribution"]; ok {
			t.Error("compaction copied recorded attribution in a run that does not export")
		}
		if _, ok := raw["input_tokens"]; !ok {
			t.Errorf("compaction copy lost its other raw fields: %v", raw)
		}
	}
}

// --- ToolDefinitions caching ---

func TestCachedToolDefs_MatchUncached(t *testing.T) {
	t.Parallel()
	// Verify that cached tool definitions contain all registered profile tools.
	// Expected names are derived directly from profile.ToolDefinitions() filtered
	// by reg.RegisteredNames() — the "uncached" path — so a silent drop in
	// rebuildToolDefsCache would cause names to go missing here.
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	defs := sess.ToolDefinitions()
	if len(defs) == 0 {
		t.Fatal("ToolDefinitions returned empty list")
	}

	// Build the expected wire names independently from the cache:
	// each profile tool that is registered in the registry should appear
	// in ToolDefinitions under its provider-mapped (wire) name.
	registered := sess.reg.RegisteredNames()
	nameMap := sess.profile.ToolNameMap() // canonical → wire; nil means identity
	wantNames := make(map[string]bool)
	for _, td := range sess.profile.ToolDefinitions() {
		if !registered[td.Name] {
			continue
		}
		wireName := td.Name
		if n, ok := nameMap[td.Name]; ok {
			wireName = n
		}
		wantNames[wireName] = true
	}
	if sess.hasDeferredToolsLocked() {
		wantNames["tool_search"] = true
	}
	if len(wantNames) == 0 {
		t.Fatal("no registered profile tools found — test precondition violated")
	}

	gotNames := make(map[string]bool, len(defs))
	for _, td := range defs {
		gotNames[td.Name] = true
	}
	for name := range wantNames {
		if !gotNames[name] {
			t.Errorf("tool %q (from profile+registry) missing in ToolDefinitions", name)
		}
	}
}

func TestCachedToolDefs_AlwaysIncludesCommunicate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	resultName := sess.resultToolName()
	defs := sess.ToolDefinitions()
	found := false
	for _, td := range defs {
		if td.Name == resultName {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("communicate tool %q should always be present", resultName)
	}
}

func TestCachedToolDefs_IncludesMCPTools(t *testing.T) {
	t.Parallel()
	// MCP tools should be included in the cached list.
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	// Simulate MCP tools by adding to mcpTools and registering.
	mcpTool := llm.ToolDefinition{
		Name:        "mcp__server__tool1",
		Description: "An MCP tool",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
	}
	sess.mcp.SetToolDefinitions(append(sess.mcp.ToolDefinitions(), mcpTool))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: mcpTool,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})

	// Rebuild cache after adding MCP tool.
	sess.rebuildToolDefsCache()

	defs := sess.ToolDefinitions()
	found := false
	for _, td := range defs {
		if td.Name == "mcp__server__tool1" {
			found = true
			break
		}
	}
	if !found {
		t.Error("MCP tool not found in ToolDefinitions")
	}
}

func TestCachedToolDefs_IncludesRegistryOnlyTools(t *testing.T) {
	t.Parallel()
	// Tools registered directly on the registry should be included.
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	// Register a custom tool directly.
	customTool := tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "custom_tool",
			Description: "A custom tool",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}
	_ = sess.reg.Register(customTool)

	// Rebuild cache to pick up new tool.
	sess.rebuildToolDefsCache()

	defs := sess.ToolDefinitions()
	found := false
	for _, td := range defs {
		if td.Name == "custom_tool" {
			found = true
			break
		}
	}
	if !found {
		t.Error("custom tool not found in ToolDefinitions")
	}
}

// --- web_search function tool absent across all providers ---

func TestToolDefs_WebSearchExcludedForAllProviders(t *testing.T) {
	t.Parallel()
	// The legacy Gemini web_search function tool was removed; no provider
	// profile advertises a client-side web_search function tool.
	for _, tc := range []struct {
		name    string
		profile *provider.Profile
		adapter string
		want    bool // true = web_search should be present
	}{
		{"anthropic", newAnthropicProfile("claude-test"), "anthropic", false},
		{"openai", NewOpenAIProfile("gpt-test"), "openai", false},
		{"gemini", newGeminiProfile("gemini-test"), "gemini", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: tc.adapter})

			sess := newSession(t, withClient(c), withProfile(tc.profile), withDir(dir), withConfig(SessionConfig{}))
			defer sess.Close()

			defs := sess.ToolDefinitions()
			found := false
			for _, td := range defs {
				if td.Name == "web_search" {
					found = true
					break
				}
			}
			if found != tc.want {
				if tc.want {
					t.Error("web_search tool should be present for Gemini but was not found")
				} else {
					t.Errorf("web_search function tool should NOT be in tool definitions for %s (causes duplicate name with native web search)", tc.name)
				}
			}
		})
	}
}

func TestToolDefs_NoDuplicateNames(t *testing.T) {
	t.Parallel()
	// Verify that no provider profile produces duplicate tool names in
	// ToolDefinitions, which would be rejected by APIs like Anthropic.
	for _, tc := range []struct {
		name    string
		profile *provider.Profile
		adapter string
	}{
		{"anthropic", newAnthropicProfile("claude-test"), "anthropic"},
		{"openai", NewOpenAIProfile("gpt-test"), "openai"},
		{"gemini", newGeminiProfile("gemini-test"), "gemini"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: tc.adapter})

			sess := newSession(t, withClient(c), withProfile(tc.profile), withDir(dir), withConfig(SessionConfig{}))
			defer sess.Close()

			defs := sess.ToolDefinitions()
			seen := make(map[string]bool, len(defs))
			for _, td := range defs {
				if seen[td.Name] {
					t.Errorf("duplicate tool name %q in ToolDefinitions", td.Name)
				}
				seen[td.Name] = true
			}
		})
	}
}

func TestToolDefs_MCPToolSameNameAsProfileTool_NoDuplicate(t *testing.T) {
	t.Parallel()
	// If an MCP tool has the same name as a profile tool (unlikely due to
	// namespacing, but possible), it should not produce a duplicate in the
	// tool definitions sent to the API.
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "anthropic"})

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	// Inject an MCP tool with the same name as a profile tool.
	mcpTool := llm.ToolDefinition{
		Name:        "shell",
		Description: "MCP shell (conflict)",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
	}
	sess.mcp.SetToolDefinitions(append(sess.mcp.ToolDefinitions(), mcpTool))
	// The tool is already registered via registerCoreTools, so it's in registered.
	sess.rebuildToolDefsCache()

	defs := sess.ToolDefinitions()
	count := 0
	for _, td := range defs {
		if td.Name == "shell" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 'shell' tool, got %d", count)
	}
}

// --- Issue 2: History copy reduction ---

func TestHistoryCopyReduction_ContextAndExpansionShareCopy(t *testing.T) {
	t.Parallel()
	// Verify that context management and history expansion produce
	// correct results when sharing a single history copy.
	dir := t.TempDir()
	c := llm.NewClient()

	shellCall := func(id string) llm.ToolCallData {
		raw, _ := json.Marshal(map[string]any{
			"command":     "echo hello",
			"description": "test",
		})
		return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
	}

	comm := communicateCall("c1", "done after tools")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(shellCall("s1"))
	}, func(req llm.Request) llm.Response {
		// Verify history has the tool result from round 0.
		hasToolResult := false
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleTool {
				hasToolResult = true
				break
			}
		}
		if !hasToolResult {
			t.Error("round 1 should see tool result from round 0")
		}
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "test", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "done after tools" {
		t.Fatalf("got %q, want %q", out, "done after tools")
	}
	sess.Close()
}

func TestAfterAction_ReceivesCurrentHistory(t *testing.T) {
	t.Parallel()
	// Verify that AfterAction sees the full history including the latest tool results.
	dir := t.TempDir()
	c := llm.NewClient()

	shellCall := func(id string) llm.ToolCallData {
		raw, _ := json.Marshal(map[string]any{
			"command":     "echo ok",
			"description": "test",
		})
		return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
	}
	comm := communicateCall("c1", "done")

	var afterActionHistory []schema.Turn
	spy := &spyStrategy{
		toolsDefs: nil,
	}

	// Override AfterAction to capture what it sees.
	capturer := &afterActionCapture{
		spyStrategy: spy,
		onAfterAction: func(history []schema.Turn) {
			afterActionHistory = append([]schema.Turn{}, history...)
		},
	}

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(shellCall("s1"))
	}, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{contextStrategyOverride: capturer},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = sess.ProcessInput(ctx, "test", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// AfterAction should have been called and should see tool results.
	if len(afterActionHistory) == 0 {
		t.Fatal("AfterAction was never called with history")
	}

	// The history should contain at least: user input, assistant (tool call), tool results.
	hasToolResults := false
	for _, turn := range afterActionHistory {
		if turn.Kind == schema.TurnToolResults {
			hasToolResults = true
			break
		}
	}
	if !hasToolResults {
		t.Error("AfterAction history should contain tool results")
	}
}

// afterActionCapture wraps a spyStrategy and captures the history passed to AfterAction.
type afterActionCapture struct {
	*spyStrategy
	onAfterAction func(history []schema.Turn)
}

func (a *afterActionCapture) AfterAction(ctx context.Context, history []schema.Turn, client *llm.Client) error {
	if a.onAfterAction != nil {
		a.onAfterAction(history)
	}
	return a.spyStrategy.AfterAction(ctx, history, client)
}

// --- Issue 3: System prompt caching ---

func TestCachedSystemPromptComponents_SkillList(t *testing.T) {
	t.Parallel()
	// Verify that prompt data reflects the discovered skills. Memory is bound
	// and save-capable here, and the fixture has no display_html tool, so
	// building-html-apps is the one skill production would drop; this
	// projectless fixture excludes it by identifier instead of re-deriving
	// that availability. A session without the save tools would likewise drop
	// gardening-memory (see TestMemoryGardeningSkillGatedBySaveCapability).
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if len(sess.skills.Catalog().Entries) == 0 {
		t.Fatal("no skills discovered; the length comparison below would be vacuous")
	}
	want := 0
	for _, d := range sess.skills.Catalog().ModelEntries() {
		if !skill.IsAutoDisclosedGuideSkill(d) && d.CatalogName != "building-html-apps" {
			want++
		}
	}
	if got := len(data.Skills); got != want {
		t.Errorf("buildPromptData skills length %d != expected non-auto-disclosed %d", got, want)
	}
}

func TestCachedSystemPromptComponents_DoesNotDuplicateMCPToolDescriptions(t *testing.T) {
	t.Parallel()
	// Verify MCP tool descriptions stay in provider tool definitions, not duplicated in the cached prompt.
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	// Add an MCP tool and rebuild to test that the rendered prompt includes it.
	mcpTool := llm.ToolDefinition{
		Name:        "mcp__test__tool",
		Description: "Test MCP tool",
	}
	sess.mcp.SetToolDefinitions(append(sess.mcp.ToolDefinitions(), mcpTool))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: mcpTool,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	sess.refreshSystemPromptCache(sess.env)
	sess.rebuildToolDefsCache()

	if strings.Contains(sess.cachedSystemPrompt, "Test MCP tool") {
		t.Errorf("cached system prompt should not duplicate MCP tool description, got: %q", sess.cachedSystemPrompt)
	}

	found := false
	for _, td := range sess.ToolDefinitions() {
		if td.Name == "mcp__test__tool" && td.Description == "Test MCP tool" {
			found = true
		}
	}
	if !found {
		t.Fatal("MCP tool description should remain present in provider tool definitions")
	}
}

func TestCachedSystemPromptComponents_UsesProviderVisibleToolNames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName: "reviewer",
	}))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !slices.Contains(data.CallableToolNames, "exec_command") {
		t.Fatalf("CallableToolNames = %q, want the provider-visible exec_command", data.CallableToolNames)
	}
	if slices.Contains(data.CallableToolNames, "shell") {
		t.Fatalf("CallableToolNames = %q, must not list the canonical shell", data.CallableToolNames)
	}
	if slices.Contains(data.UnavailableProfileToolNames, "exec_command") {
		t.Fatalf("UnavailableProfileToolNames = %q, must not mark exec_command unavailable", data.UnavailableProfileToolNames)
	}
}

func TestSystemPromptConsistency_WithAndWithoutCache(t *testing.T) {
	t.Parallel()
	// The system prompt produced with caching should match the prompt that is
	// actually sent to the model.
	dir := t.TempDir()
	c := llm.NewClient()

	var capturedSysPrompt string
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		// Capture the system prompt from the first round.
		if len(req.Messages) > 0 && req.Messages[0].Role == llm.RoleSystem {
			capturedSysPrompt = req.Messages[0].Text()
		}
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		NonInteractive: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	referencePrompt := sess.cachedSystemPrompt

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// The prompt used in processOneInput should match the reference.
	if capturedSysPrompt != referencePrompt {
		// Find first difference for debugging.
		minLen := min(len(referencePrompt), len(capturedSysPrompt))
		diffIdx := minLen
		for i := range minLen {
			if capturedSysPrompt[i] != referencePrompt[i] {
				diffIdx = i
				break
			}
		}
		t.Errorf("system prompt mismatch at byte %d (of %d vs %d):\ncaptured: ...%q...\nreference: ...%q...",
			diffIdx, len(capturedSysPrompt), len(referencePrompt),
			safeSubstring(capturedSysPrompt, diffIdx-20, diffIdx+40),
			safeSubstring(referencePrompt, diffIdx-20, diffIdx+40))
	}
}

func safeSubstring(s string, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > len(s) {
		end = len(s)
	}
	if start >= end {
		return ""
	}
	return s[start:end]
}

// --- Benchmark ---

// Issue 1: Project docs should be loaded once at init, not every round
// ---------------------------------------------------------------------------

func TestSession_ProjectDocsLoadedOnceAtInit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a project doc file so LoadProjectDocs has something to find.
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# My Agent\nHello"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	c := llm.NewClient()
	c.Register(&snapshotFakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		// The count below is of repo docs only, so the personal doc is pointed at nothing regardless of the environment.
		AgentsDocPath: filepath.Join(dir, "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Session should have cached project docs.
	if len(sess.projectDocs) != 1 {
		t.Fatalf("projectDocs = %d, want the one doc written into the working directory: %+v", len(sess.projectDocs), sess.projectDocs)
	}
}

func TestSession_CachedProjectDocsUsedInSystemPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a project doc.
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("cached-doc-content"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	c := llm.NewClient()
	adapter := &snapshotFakeAdapter{name: "openai"}
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// The system prompt sent to the LLM should contain the cached doc content.
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least 1 LLM request")
	}
	// System prompt is the first message (role=system).
	if len(reqs[0].Messages) == 0 {
		t.Fatal("expected at least 1 message in request")
	}
	sys := reqs[0].Messages[0].Text()
	if !strings.Contains(sys, "cached-doc-content") {
		t.Fatalf("system prompt should contain cached project doc content, got: %s", sys[:min(200, len(sys))])
	}
}

func TestSession_PersonalDocUsedInSystemPrompt(t *testing.T) {
	// t.Setenv rules out t.Parallel, and the config root has to be a temp dir so
	// the run never picks up the developer's own personal doc.
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	configRoot := filepath.Join(configHome, "evener")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, UserDocFile), []byte("personal-doc-content"), 0o644); err != nil {
		t.Fatalf("write personal %s: %v", UserDocFile, err)
	}

	// The working directory holds no instruction file at all: the personal doc
	// reaches the prompt only through the session's config-root wiring.
	dir := t.TempDir()

	c := llm.NewClient()
	adapter := &snapshotFakeAdapter{name: "openai"}
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		testOnly:              testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least 1 LLM request")
	}
	// System prompt is the first message (role=system).
	if len(reqs[0].Messages) == 0 {
		t.Fatal("expected at least 1 message in request")
	}
	sys := reqs[0].Messages[0].Text()
	if !strings.Contains(sys, "personal-doc-content") {
		t.Fatalf("system prompt should contain the personal doc content, got: %s", sys[:min(200, len(sys))])
	}
}

// ---------------------------------------------------------------------------
// Issue 2: SessionMeta — lightweight save instead of full snapshot
// ---------------------------------------------------------------------------

func testSessionMeta() schema.SessionMeta {
	return schema.SessionMeta{
		ID:        "01JTEST_META_00000000001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			MaxToolRoundsPerInput: 200,
			ReasoningEffort:       "high",
		},
		EnvInfo: schema.EnvironmentInfo{
			WorkingDir: "/tmp/test",
			Platform:   "linux",
			IsGitRepo:  true,
			GitBranch:  "main",
		},
		CreatedAt: time.Date(2025, 1, 15, 10, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2025, 1, 15, 10, 5, 0, 0, time.UTC),
		TurnCount: 2,
	}
}

func TestSessionMeta_JSONRoundTrip(t *testing.T) {
	t.Parallel()
	orig := testSessionMeta()
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got schema.SessionMeta
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ID != orig.ID {
		t.Fatalf("id: got %q want %q", got.ID, orig.ID)
	}
	if got.ProfileID != orig.ProfileID {
		t.Fatalf("profile_id: got %q want %q", got.ProfileID, orig.ProfileID)
	}
	if got.Model != orig.Model {
		t.Fatalf("model: got %q want %q", got.Model, orig.Model)
	}
	if got.TurnCount != orig.TurnCount {
		t.Fatalf("turn_count: got %d want %d", got.TurnCount, orig.TurnCount)
	}
	if !got.CreatedAt.Equal(orig.CreatedAt) {
		t.Fatalf("created_at: got %v want %v", got.CreatedAt, orig.CreatedAt)
	}
}

func TestSaveSessionMeta_CreatesMetaFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	meta := testSessionMeta()

	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	// File should exist at sessions/<id>.meta.json
	path := filepath.Join(dir, "sessions", meta.ID+".meta.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// Should be compact JSON (no indentation).
	if strings.Contains(string(data), "  ") {
		t.Fatal("meta.json should use compact JSON (no indentation)")
	}

	var got schema.SessionMeta
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal saved file: %v", err)
	}
	if got.ID != meta.ID {
		t.Fatalf("saved id: got %q want %q", got.ID, meta.ID)
	}
}

func TestLoadSessionMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	meta := testSessionMeta()

	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	got, err := schema.LoadSessionMeta(dir, meta.ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got.ID != meta.ID {
		t.Fatalf("id: got %q want %q", got.ID, meta.ID)
	}
	if got.Model != meta.Model {
		t.Fatalf("model: got %q want %q", got.Model, meta.Model)
	}
	if got.ProfileID != meta.ProfileID {
		t.Fatalf("profile_id: got %q want %q", got.ProfileID, meta.ProfileID)
	}
	if got.TurnCount != meta.TurnCount {
		t.Fatalf("turn_count: got %d want %d", got.TurnCount, meta.TurnCount)
	}
	if got.Config.MaxToolRoundsPerInput != meta.Config.MaxToolRoundsPerInput {
		t.Fatalf("config.max_tool_rounds_per_input: got %d want %d", got.Config.MaxToolRoundsPerInput, meta.Config.MaxToolRoundsPerInput)
	}
	if got.Config.ReasoningEffort != meta.Config.ReasoningEffort {
		t.Fatalf("config.reasoning_effort: got %q want %q", got.Config.ReasoningEffort, meta.Config.ReasoningEffort)
	}
	if got.EnvInfo.WorkingDir != meta.EnvInfo.WorkingDir {
		t.Fatalf("env_info.working_dir: got %q want %q", got.EnvInfo.WorkingDir, meta.EnvInfo.WorkingDir)
	}
}

func TestLoadSessionMeta_NotFound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, err := schema.LoadSessionMeta(dir, "NONEXISTENT")
	if err == nil {
		t.Fatal("expected error for nonexistent meta")
	}
}

func TestListSessionMetas_SortedByUpdatedAt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	meta1 := testSessionMeta()
	meta1.ID = "02wMz5Txv1C3Hut0M8GCeB"
	meta1.UpdatedAt = time.Date(2025, 1, 15, 10, 0, 0, 0, time.UTC)

	meta2 := testSessionMeta()
	meta2.ID = "02wMz5Txv2enqVTitaig6F"
	meta2.UpdatedAt = time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)

	meta3 := testSessionMeta()
	meta3.ID = "02wMz5TxvEMoJEDTDGOTil"
	meta3.UpdatedAt = time.Date(2025, 1, 15, 11, 0, 0, 0, time.UTC)

	for _, m := range []schema.SessionMeta{meta1, meta2, meta3} {
		if err := schema.SaveSessionMeta(dir, m); err != nil {
			t.Fatalf("SaveSessionMeta %s: %v", m.ID, err)
		}
	}

	list, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("list length: got %d want 3", len(list))
	}
	// Most recently updated first.
	if list[0].ID != meta2.ID {
		t.Fatalf("list[0].id: got %q want %q", list[0].ID, meta2.ID)
	}
	if list[1].ID != meta3.ID {
		t.Fatalf("list[1].id: got %q want %q", list[1].ID, meta3.ID)
	}
	if list[2].ID != meta1.ID {
		t.Fatalf("list[2].id: got %q want %q", list[2].ID, meta1.ID)
	}
}

func TestListSessionMetas_EmptyDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	list, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected empty list, got %d", len(list))
	}
}

func TestSession_MaybeAutoSave_WritesMetaNotSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&snapshotFakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		StateDir:              dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// Should find a .meta.json file, not a full .json snapshot.
	sessDir := filepath.Join(dir, "sessions")
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	foundMeta := false
	foundFullSnapshot := false
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".meta.json") {
			foundMeta = true
		}
		if strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".meta.json") && !strings.HasSuffix(name, ".transcript.jsonl") {
			foundFullSnapshot = true
		}
	}

	if !foundMeta {
		t.Fatal("expected .meta.json file after ProcessInput")
	}
	if foundFullSnapshot {
		t.Fatal("should not write full .json snapshot from maybeAutoSave (only .meta.json)")
	}
}

func TestSession_Meta_ReturnsLightweightMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&snapshotFakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	meta := sess.Meta()

	if meta.ID != sess.ID() {
		t.Fatalf("id: got %q want %q", meta.ID, sess.ID())
	}
	if meta.ProfileID != "openai" {
		t.Fatalf("profile_id: got %q want %q", meta.ProfileID, "openai")
	}
	if meta.Model != "gpt-5.2" {
		t.Fatalf("model: got %q want %q", meta.Model, "gpt-5.2")
	}
}

func TestRestoreSession_FromMetaAndTranscript(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	meta := schema.SessionMeta{
		ID:        "01JTEST_META_RESTORE_001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 200},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: dir},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		TurnCount: 2,
	}

	// Write a transcript file with history.
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("transcript-msg")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("transcript-reply")),
	)

	c := llm.NewClient()
	adapter := &snapshotFakeAdapter{name: "openai"}
	c.Register(adapter)

	sess, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	if sess.ID() != meta.ID {
		t.Fatalf("id: got %q want %q", sess.ID(), meta.ID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least 1 LLM request")
	}

	// The restored history should come from the transcript.
	var userTexts []string
	for _, m := range reqs[0].Messages {
		if m.Role == llm.RoleUser {
			userTexts = append(userTexts, m.Text())
		}
	}

	foundTranscript := false
	for _, text := range userTexts {
		if text == "transcript-msg" {
			foundTranscript = true
		}
	}
	if !foundTranscript {
		t.Fatalf("expected transcript history in restored session, got user texts: %v", userTexts)
	}
}

func TestRestoreSessionFromMeta_NoTranscript_StartsClean(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	meta := schema.SessionMeta{
		ID:        "01JTEST_META_CLEAN_001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 200},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: dir},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		TurnCount: 0,
	}

	c := llm.NewClient()
	adapter := &snapshotFakeAdapter{name: "openai"}
	c.Register(adapter)

	sess, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "test", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Should process fine with no history.
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least 1 LLM request")
	}
}

func TestRestoreSessionFromMeta_TranscriptWithCompaction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	meta := schema.SessionMeta{
		ID:        "01JTEST_META_COMPACT_001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 200},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: dir},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		TurnCount: 5,
	}

	// Write a transcript with compaction.
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("old-msg")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("old-reply")),
		schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT] Summary")),
		schema.NewTurn(schema.TurnUserInput, llm.User("post-compact-msg")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("post-compact-reply")),
	)

	c := llm.NewClient()
	adapter := &snapshotFakeAdapter{name: "openai"}
	c.Register(adapter)

	sess, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least 1 LLM request")
	}

	var userTexts []string
	for _, m := range reqs[0].Messages {
		if m.Role == llm.RoleUser {
			userTexts = append(userTexts, m.Text())
		}
	}

	// Should have checkpoint + post-compact, NOT old-msg.
	foundCheckpoint := false
	foundPostCompact := false
	foundOld := false
	for _, text := range userTexts {
		if strings.Contains(text, "[CONTEXT CHECKPOINT]") {
			foundCheckpoint = true
		}
		if text == "post-compact-msg" {
			foundPostCompact = true
		}
		if text == "old-msg" {
			foundOld = true
		}
	}

	if !foundCheckpoint {
		t.Fatalf("expected checkpoint, got user texts: %v", userTexts)
	}
	if !foundPostCompact {
		t.Fatalf("expected post-compact message, got user texts: %v", userTexts)
	}
	if foundOld {
		t.Fatalf("pre-compaction messages should not appear, got user texts: %v", userTexts)
	}
}

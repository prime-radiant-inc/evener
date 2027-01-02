package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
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

// toolShapedMention matches the two forms a shipped prompt uses to name a tool:
// a snake_case identifier (use_skill, delegate_send — no English word looks like
// that), and a backticked bare name (`shell`, `communicate`), which is how the
// prompts distinguish the tool from the ordinary word.
var toolShapedMention = regexp.MustCompile("`([a-z][a-z0-9_]*)`|\\b([a-z][a-z0-9]*(?:_[a-z0-9]+)+)\\b")

// mentionsAllowedWithoutTheTool records the audited exceptions: prompt text
// that names a tool the agent does NOT have, because it is talking about the
// name rather than instructing a call. Every entry needs a reason; anything not
// listed here must be in the agent's own surface.
var mentionsAllowedWithoutTheTool = map[string][]string{
	// The doctor's forensic contract is that a tool NAME appearing in assistant
	// text is not evidence the tool ran. It has to print the name to say so.
	"internal/bundled/agents/doctor.md": {"delegate_send"},
}

// mentionCapWithoutTheTool is how many times every assembled prompt may name a
// tool the agent lacks because the text talks about the name. A mention past
// the cap is an instruction to call the tool, so a gate that stops working
// cannot hide behind the audited mention.
var mentionCapWithoutTheTool = map[string]int{
	// communicate.md.tmpl names the job_watch FRAME kind, not the tool: a
	// delegate spawned with watch_parent receives watch frames without ever
	// being able to create a watch, and that paragraph tells it how to answer
	// one.
	"job_watch": 1,
}

// TestShippedPromptsOnlyNameToolsTheSessionHas is the prompt half of the rule
// ruled 2026-08-06: a canned instruction may not name a tool the session does
// not have. It sweeps the ASSEMBLED system prompt of a real delegate for each
// shipped agent type — base sections, provider appends, and the agent's own
// role body, exactly what the model is handed — against that delegate's real
// registry. Sweeping the role body alone cannot see this: the base sections are
// the bulk of the prompt and were the bulk of the bug (a page of transcript-tool
// instructions handed to ten agents that have no transcript tool).
func TestShippedPromptsOnlyNameToolsTheSessionHas(t *testing.T) {
	t.Parallel()
	parent := promptSweepParentSession(t)

	var findings []string
	for source, agent := range bundledTypedAgentsForTest(t) {
		agentType := agent.Name
		parent.plugins.agents[agentType] = agent

		prepared := prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType})
		child := prepared.sub.sess
		surface := child.reg.RegisteredNames()
		for _, visible := range child.providerVisibleToolNames(child.reg.Names()) {
			surface[visible] = true
		}
		prompt := stripToolInventory(child.cachedSystemPrompt)
		if strings.TrimSpace(prompt) == "" {
			t.Fatalf("%s: rendered no system prompt to sweep", source)
		}
		for name, n := range toolMentionCounts(prompt, parent.reg.RegisteredNames()) {
			if surface[name] || hasString(mentionsAllowedWithoutTheTool[source], name) {
				continue
			}
			if n > mentionCapWithoutTheTool[name] {
				findings = append(findings, fmt.Sprintf("%s (%s): %s, named %d time(s), audited cap %d",
					source, agentType, name, n, mentionCapWithoutTheTool[name]))
			}
		}
		child.Close()
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("%d assembled prompt(s) instruct a tool the agent cannot call. Gate the "+
			"section on {{ if .HasTool \"<name>\" }}, add the tool to that agent's tools: "+
			"list, or — if the text only talks ABOUT the name — record it in "+
			"mentionsAllowedWithoutTheTool or mentionCapWithoutTheTool with a reason:\n%s",
			len(findings), strings.Join(findings, "\n"))
	}
}

// promptSweepParentSession is a root session that renders REAL system prompts
// (no minimalSystemPrompt shortcut) and can delegate, so its children render
// theirs too.
func promptSweepParentSession(t *testing.T) *Session {
	t.Helper()
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		// A state dir registers find_session_transcripts, which puts that name in
		// the sweep's vocabulary and so checks its gate.
		StateDir: t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
			sandboxProber:   bwrapCapableProber(t.TempDir()),
		},
	}))
	s.delegationAllowance = 2
	return s
}

// stripToolInventory removes the tools section's two generated name lists. They
// are an inventory, not an instruction — and the second one exists precisely to
// tell the model which provider tools it CANNOT call here, so sweeping it would
// flag the very mechanism that reports unavailability.
func stripToolInventory(prompt string) string {
	var out []string
	inInventory := false
	for line := range strings.SplitSeq(prompt, "\n") {
		switch {
		case strings.HasPrefix(line, "Currently callable tools:"),
			strings.HasPrefix(line, "Provider tools currently unavailable here:"):
			inInventory = true
			continue
		case inInventory && strings.HasPrefix(line, "- `"):
			continue
		default:
			inInventory = false
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// toolMentionCounts counts, by name, how often a prompt body names each
// registered tool.
func toolMentionCounts(body string, registered map[string]bool) map[string]int {
	counts := map[string]int{}
	for _, m := range toolShapedMention.FindAllStringSubmatch(body, -1) {
		name := m[1]
		if name == "" {
			name = m[2]
		}
		if registered[name] {
			counts[name]++
		}
	}
	return counts
}

// TestBundledPromptBodiesOnlyNameToolsTheirAgentHas keeps the cheap, direct
// check on the role bodies themselves, so a bad frontmatter/body pair is named
// as such rather than found buried in an assembled prompt.
func TestBundledPromptBodiesOnlyNameToolsTheirAgentHas(t *testing.T) {
	t.Parallel()
	registered := newTestSession(t).reg.RegisteredNames()

	var findings []string
	for source, agent := range bundledTypedAgentsForTest(t) {
		surface := bundledAgentSurfaceForTest(agent, registered)
		for name := range toolMentionCounts(agent.SystemPrompt, registered) {
			if surface[name] || hasString(mentionsAllowedWithoutTheTool[source], name) {
				continue
			}
			findings = append(findings, source+": "+name)
		}
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("%d shipped role prompt(s) instruct a tool their own agent cannot call:\n%s",
			len(findings), strings.Join(findings, "\n"))
	}
}

// bundledAgentSurfaceForTest returns the tool names a delegate running this
// agent can actually call, via the same policy the spawn path uses.
func bundledAgentSurfaceForTest(agent plugin.Agent, registered map[string]bool) map[string]bool {
	allTools, allowed, denied := baseSubagentToolPolicy(&agent, true)
	surface := map[string]bool{}
	if allTools || len(allowed) == 0 {
		for name := range registered {
			surface[name] = true
		}
		for _, name := range denied {
			delete(surface, name)
		}
		return surface
	}
	for _, name := range allowed {
		surface[name] = true
	}
	// Restrict never removes the result tool; a session may
	// rename it, so ask the default rather than hardcoding "communicate".
	surface[(&Session{}).resultToolName()] = true
	return surface
}

// bundledTypedAgentsForTest returns every agent shipped inside the binary that
// declares an explicit tools: allowlist — the built-in agents plus the
// coordinator-workflow plugin's agents — keyed by a label naming its source.
func bundledTypedAgentsForTest(t *testing.T) map[string]plugin.Agent {
	t.Helper()
	out := map[string]plugin.Agent{}
	builtins, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	for name, agent := range builtins {
		out["internal/bundled/agents/"+name+".md"] = agent
	}
	for name, agent := range coordinatorWorkflowPublicAgentsForTest(t) {
		out["internal/bundled/plugins/coordinator-workflow/agents/"+name+".md"] = agent
	}
	return out
}

// TestBundledAgentToolListsNameRegisteredTools keeps a shipped agent's tools:
// frontmatter honest. That list is an ALLOWLIST: baseSubagentToolPolicy hands
// it to Registry.Restrict, which DELETES every registered tool
// not in the list and does nothing at all for a listed name it cannot find. A
// name that is not a registered tool is therefore a silent no-op — the agent
// ships without the capability its own frontmatter claims, no error is raised,
// and nothing reports it. Kata eb5m found the coordinator naming
// job_read_output, unregistered since cf84923c6 (2026-06-23).
func TestBundledAgentToolListsNameRegisteredTools(t *testing.T) {
	cfg := minimalTestSessionConfig(t)
	cfg.CodeMode = true
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return nil, errors.New("unused stub")
		},
	})
	t.Cleanup(pool.Close)
	cfg.codeWorkerPool = pool
	registered := newSession(t, withConfig(cfg)).reg.RegisteredNames()
	var findings []string
	for source, agent := range bundledTypedAgentsForTest(t) {
		for _, name := range agent.Tools {
			if !registered[name] {
				findings = append(findings, source+": "+name)
			}
		}
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("bundled agents name %d tool(s) that are not in the registry. A "+
			"tools: entry is an allowlist intersected with the registry, so an "+
			"unregistered name grants nothing and reports nothing (kata eb5m):\n%s",
			len(findings), strings.Join(findings, "\n"))
	}
}

// TestCoordinatorWorkflowCoordinatorCanReadAJob pins the capability the
// coordinator lost when job_read_output was unregistered and its frontmatter
// was not updated: with no job_status and no read_transcript, a coordinator
// that starts a job can never see the job's state or its output, and the
// delegate result is the only evidence it ever gets. Those two tools are the
// landed replacement surface (docs/internals/job-control.md, "Reading job output").
func TestCoordinatorWorkflowCoordinatorCanReadAJob(t *testing.T) {
	t.Parallel()
	coord := coordinatorWorkflowAgentForTest(t, "coordinator")
	for _, want := range []string{"job_status", "read_transcript"} {
		if !hasString(coord.Tools, want) {
			t.Fatalf("coordinator tools = %+v, want %q so it can read a job it started", coord.Tools, want)
		}
	}
}

func TestBundledExplicitToolSurfaceIncludesRecoveryReader(t *testing.T) {
	s := newTestSession(t)
	var findings []string
	for source, agentDef := range bundledTypedAgentsForTest(t) {
		if len(agentDef.Tools) == 0 || !s.reg.RequiresOutputRecovery(agentDef.Tools) {
			continue
		}
		effective := ensureRecoveryReader(agentDef.Tools, s.reg)
		if !hasString(effective, "read_transcript") {
			findings = append(findings, source)
		}
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("explicit bundled tool surfaces can truncate output without read_transcript:\n%s", strings.Join(findings, "\n"))
	}
}

// turnOpening records how a turn of a given EntryKind acquires the identity a
// client addresses it by.
//
// Why this table exists: a turn whose opening event carries no identity opens
// under the AppWire projection's own turn_<n>, which the daemon's mutation
// preconditions never accept — so Steer, Send and Stop all fail on it, and the
// composer shows nothing at all (katas 7vmd, 2f41). That reached production
// because the naming mechanism was designed against the kinds someone had in
// mind at the time, and two of the five were not among them.
//
// WHAT THIS AUDIT CATCHES: a kind added to the EntryKind block without anyone
// deciding how its turns are named, AND a row whose label is not what the kind
// does. Each live label names a distinct, observable behaviour, so
// TestEveryTurnOpeningLabelMatchesTheKindsBehaviour runs one real turn per kind
// and reads the answer off the event stream instead of trusting the row (kata
// vxz3). Writing unservedSoUnaddressable next to a kind that opens a named turn
// on a served session now fails.
//
// WHAT IT STILL DOES NOT: check the one label with no behaviour to observe.
// noProductionProducer says nothing dispatches the kind, so there is no turn to
// run and a kind wearing it is skipped. Claiming it therefore takes TWO
// deliberate edits -- the row, and kindsNothingDispatches -- so a probe that
// goes red cannot be silenced by quietly relabelling its kind. What no test can
// do is confirm the claim itself: that a producer really is absent stays a grep
// and a reviewer's judgement.
type turnOpening string

const (
	// opensOnItsContentEvent: the event that opens the turn already carries a
	// StableTurnID — EventUserInput, EventGoalContinuation.
	opensOnItsContentEvent turnOpening = "content-event"
	// opensOnTurnStarted: the turn has no content event of its own, so it
	// announces itself with EventTurnStarted.
	opensOnTurnStarted turnOpening = "turn-started"
	// unservedSoUnaddressable: the kind only ever runs on a child session,
	// which has no authoritative consumer and takes no client mutations, so no
	// client can name its turns. Pinned by
	// TestPreparedSubagentGetsNoAuthoritativeConsumer.
	unservedSoUnaddressable turnOpening = "unserved"
	// noProductionProducer: nothing outside tests ever dispatches this kind.
	// Wiring one up means choosing one of the labels above first.
	//
	// This is a DEBT MARKER, not a resting state, and it has a precedent.
	// EntryWatchDelivery wore it after its only producer -- subagent.run's
	// runFromWatch branch -- was deleted with the dormant delegate job schema
	// (2a94f56d1). It then sat here for three months while six unreachable
	// branches accumulated readers, and it took an adversarial branch review to
	// file the removal (kata z5fm). The label was honest and correct; what was
	// missing is that nothing obliged anyone to act on it. Read a kind wearing
	// this as on the clock.
	//
	// z5fm's first draft deleted this label outright, on the theory that a kind
	// nothing dispatches is residue rather than a seam. That was wrong twice
	// over. It disarms the detector on the strength of the detector having
	// worked -- this label is why z5fm was filed at all. And with three labels
	// and no honest option, a kind added before its producer exists (a feature
	// landing in stages) can only go green by claiming a label that is FALSE for
	// it, most plausibly unservedSoUnaddressable.
	//
	// The behaviour probes below check every OTHER label against what the kind
	// does, so a false live label is caught rather than invisible. This label is
	// the one they cannot check -- there is no turn to observe -- so wearing it
	// costs a second, deliberate edit instead: kindsNothingDispatches has to
	// name the kind too. Without the label at all, a producerless kind would
	// have no honest option left: no live label any probe could confirm, and a
	// suite red until someone invented either a producer or a lie.
	noProductionProducer turnOpening = "no-producer"
)

// validTurnOpenings closes the label vocabulary. turnOpening is a string type,
// so the map below accepts any literal at all -- a typo, or a label someone
// invents rather than choosing one of these. Keeping the set here is also what
// keeps an unused escape hatch (noProductionProducer, which no kind wears
// today) from being deleted as dead by the unused linter: the vocabulary is
// deliberately wider than what is currently spoken.
var validTurnOpenings = map[turnOpening]bool{
	opensOnItsContentEvent:  true,
	opensOnTurnStarted:      true,
	unservedSoUnaddressable: true,
	noProductionProducer:    true,
}

// probeExemptTurnOpenings records the labels no behaviour probe can check, and
// why. A label belongs here only when there is nothing to observe -- never
// because observing it is awkward.
var probeExemptTurnOpenings = map[turnOpening]string{
	// Nothing outside tests dispatches a kind wearing this, so there is no turn
	// to run and no event stream to read: the exemption IS the label's content.
	//
	// Kata z5fm already ruled on the alternative. Its first draft deleted the
	// label rather than exempting it, and that was rejected -- see
	// noProductionProducer's own comment above for the reasoning, which is not
	// re-argued here.
	noProductionProducer: "nothing dispatches this kind, so no turn of it exists to observe",
}

// kindsNothingDispatches names every EntryKind excused from the behaviour
// probe. Empty today, and it has to stay in exact agreement with the rows
// wearing a probeExemptTurnOpenings label --
// TestTheProbeExemptionNamesTheSameKindsAsTheTable is what holds the two
// together.
//
// It exists because an exemption has two halves and guarding only the label
// side leaves the cheaper lie open. Widening probeExemptTurnOpenings is an edit
// TestOnlyTheUnobservableLabelIsExemptFromTheProbe refuses; MOVING a live
// kind's row to noProductionProducer was, until this set, one edit that skipped
// that kind's probe in silence. Naming the kind here as well is what turns
// excusing a kind into a decision somebody has to make on purpose.
var kindsNothingDispatches = map[EntryKind]bool{}

// entryKindTurnOpening maps every EntryKind to how its turns acquire identity.
var entryKindTurnOpening = map[EntryKind]turnOpening{
	EntryUserInput:         opensOnItsContentEvent,
	EntryContinuation:      opensOnItsContentEvent,
	EntryGoalContinuation:  opensOnItsContentEvent,
	EntryNotification:      opensOnTurnStarted,
	EntryDelegateAttention: unservedSoUnaddressable,
	EntryRuntime:           unservedSoUnaddressable,
}

func TestEveryEntryKindDeclaresHowItsTurnOpens(t *testing.T) {
	t.Parallel()
	for kind := range entryKindCount {
		if _, ok := entryKindTurnOpening[kind]; !ok {
			t.Fatalf("EntryKind %d declares no turn opening: add it to entryKindTurnOpening. "+
				"A turn nobody named opens under an id no client can address, and Steer, "+
				"Send and Stop then fail on it silently (kata 7vmd)", kind)
		}
	}
	if len(entryKindTurnOpening) != int(entryKindCount) {
		t.Fatalf("entryKindTurnOpening has %d entries for %d kinds; a stale row hides a missing one",
			len(entryKindTurnOpening), entryKindCount)
	}
}

// TestEveryTurnOpeningLabelIsOneOfTheVocabulary keeps the table's answers
// inside the vocabulary. Without it a kind can satisfy the mandatory-claim
// audit with any string, which is the one way to pass that test while saying
// nothing.
func TestEveryTurnOpeningLabelIsOneOfTheVocabulary(t *testing.T) {
	t.Parallel()
	for kind, opening := range entryKindTurnOpening {
		if !validTurnOpenings[opening] {
			t.Fatalf("EntryKind %d declares turn opening %q, which is not one of the %d labels: "+
				"pick one, or add a new one with the argument for why the existing spellings do not fit",
				kind, opening, len(validTurnOpenings))
		}
	}
}

// --- the oracle: what each row CLAIMS, checked against what the kind DOES ---
//
// Each live label names a different observable fact about a turn of that kind:
//
//	opensOnItsContentEvent  the turn's opening content event (EventUserInput,
//	                        EventGoalContinuation) carries a StableTurnID
//	opensOnTurnStarted      the turn announces itself with EventTurnStarted
//	unservedSoUnaddressable the turn opens under no id at all, and naming one on
//	                        the session shape the kind is dispatched on refuses
//	                        with turnNameUnserved
//
// The probes below run ONE real turn per kind and read those facts off the
// event stream. Nothing on the probe path reads entryKindTurnOpening: a probe
// that took its expectation from the table it audits would reproduce exactly
// the defect this audit exists to close.

// turnOpeningObservation is what one turn of a kind actually did with its
// identity. Both fields empty means the turn opened under nothing a client
// could address.
type turnOpeningObservation struct {
	// contentEventTurnID is the StableTurnID the turn's opening content event
	// carried, or "" when it carried none (or when there was no content event).
	contentEventTurnID string
	// announcedTurnID is the TurnID EventTurnStarted carried, or "" when the
	// turn announced no boundary.
	announcedTurnID string
}

// openingTurnID is the id the turn actually opened under: its content event's
// where it had one, otherwise the boundary it announced. "" means the turn
// opened under nothing a client could address.
func (o turnOpeningObservation) openingTurnID() string {
	if o.contentEventTurnID != "" {
		return o.contentEventTurnID
	}
	return o.announcedTurnID
}

// turnOpeningRecorder collects the identity-bearing opening events a session
// emits. Registering the drain through ConsumeEventsLossless is also what marks
// the session served (session.go makes that the only writer), which is the
// precondition for a turn to be nameable at all -- so this is both the
// collector and the thing that makes the observation possible.
type turnOpeningRecorder struct {
	session *Session
	drained chan struct{}

	mu  sync.Mutex
	obs turnOpeningObservation
}

func recordTurnOpenings(s *Session) *turnOpeningRecorder {
	rec := &turnOpeningRecorder{session: s, drained: make(chan struct{})}
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		switch data := ev.Data.(type) {
		case events.UserInputData:
			rec.obs.contentEventTurnID = data.StableTurnID
		case events.GoalContinuationData:
			rec.obs.contentEventTurnID = data.StableTurnID
		case events.TurnStartedData:
			rec.obs.announcedTurnID = data.TurnID
		}
	}, func() { close(rec.drained) })
	return rec
}

// snapshot closes the session and waits for the consumer goroutine before
// reading, so the observation covers the whole stream.
//
// ProcessInputKind returning does NOT mean its events have been consumed: the
// drain runs on its own goroutine. Reading straight after the call would flake
// on a positive observation and -- worse -- pass a negative one ("this kind
// announced nothing") merely by reading first. Closing ends the drain and fires
// onDrained; that is the awaitable completion, not a sleep.
func (r *turnOpeningRecorder) snapshot() turnOpeningObservation {
	r.session.Close()
	<-r.drained
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.obs
}

// observeTurnOpeningServed drives exactly one turn of kind on a session a
// daemon drains, by the entry path production uses for that kind, and reports
// what its opening events carried.
//
// A served session is the shape that discriminates all three labels: naming is
// available there, so a kind that STILL opens nothing is one that cannot be
// named rather than one that merely was not.
func observeTurnOpeningServed(t *testing.T, kind EntryKind) turnOpeningObservation {
	t.Helper()
	s := newTestSessionForEnvctx(t)
	rec := recordTurnOpenings(s)

	// promisedTurnID is the identity the client was handed before the turn ran,
	// where the entry path hands one out at all.
	var promisedTurnID string
	switch kind {
	case EntryUserInput:
		// The daemon's own path for a user turn (cmd/evener/serve.go): turn/start
		// reserves the identity durably and the drain loop claims it.
		//
		// This is the shape that carries an identity, not the only shape of the
		// kind: ProcessPendingUserInput runs a claimed QUEUE entry as
		// EntryUserInput too, under that entry's own reserved StableTurnID.
		// Both shapes are named, so either would do here; turn/start is the one
		// a client drives directly.
		accepted, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "entrykind-audit-probe",
			Input:            []appwire.InputItem{{Type: "text", Text: "probe"}},
		})
		if err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
		if accepted.Turn.ID == "" {
			t.Fatal("turn/start handed the client no turn id; the comparison below would hold vacuously")
		}
		promisedTurnID = accepted.Turn.ID
		if _, claimed, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil {
			t.Fatalf("ProcessClientMutationStart: %v", err)
		} else if !claimed {
			t.Fatal("ProcessClientMutationStart claimed no durable start; the probe drove no turn")
		}
	default:
		if kind == EntryNotification {
			// A wake with nothing to deliver stands down as a no-op and opens no
			// turn at all, so give this one a single thing to deliver.
			s.steerKind("probe", events.SteeringKindNotification)
		}
		if kind == EntryGoalContinuation {
			// A scheduled goal wake stands down when no goal is live, so give it
			// an active goal to resolve and drive.
			if _, err := s.SetGoal(context.Background(), "probe"); err != nil {
				t.Fatalf("SetGoal(probe): %v", err)
			}
		}
		if _, err := s.ProcessInputKind(context.Background(), "probe", nil, kind); err != nil {
			t.Fatalf("ProcessInputKind(EntryKind %d): %v", kind, err)
		}
	}

	obs := rec.snapshot()

	// A probe that silently drove no turn observes no identity, which the
	// classifier would read as "this kind cannot be named" -- a pass for the
	// wrong reason on exactly the label hardest to check. The round counter is
	// the proof that a turn really ran.
	s.mu.Lock()
	rounds := s.totalRounds
	s.mu.Unlock()
	if rounds == 0 {
		t.Fatalf("the probe for EntryKind %d ran no model round, so it observed nothing "+
			"rather than observing that nothing opens the turn", kind)
	}
	// Where an identity was promised, the one on the wire has to BE it. An id
	// the session minted for itself would be just as well-formed and just as
	// unaddressable, so non-emptiness alone is not the property claimed.
	// Read through openingTurnID rather than one named field: which event opens
	// the turn is exactly what this audit classifies, so pinning the promise to
	// the content event would exempt every kind that announces instead.
	if promisedTurnID != "" && obs.openingTurnID() != promisedTurnID {
		t.Fatalf("EntryKind %d opened its turn under %q; the client was promised %q",
			kind, obs.openingTurnID(), promisedTurnID)
	}
	return obs
}

// namingRefusalOnASpawnedChild stands up a REAL prepared subagent -- the only
// session shape subagent.run dispatches an unserved kind on -- and asks it to
// name a turn. The refusal it gets back is the third labelled behaviour.
//
// It asserts on a spawned child rather than a hand-built Session because the
// claim is about the spawn path; that the path never marks a child served is
// TestPreparedSubagentGetsNoAuthoritativeConsumer's job, and this reads the
// consequence.
func namingRefusalOnASpawnedChild(t *testing.T) turnNameRefusal {
	t.Helper()
	parent := newTestSession(t)
	prepared := prepareStableChild(t, parent, delegateArgs{Task: "turn-opening audit probe"})
	child := prepared.sub.sess
	defer child.Close()

	_, refusal := child.mintRunningTurnID()
	return refusal
}

// classifyTurnOpening reports the label a kind's OBSERVED behaviour earns.
func classifyTurnOpening(t *testing.T, kind EntryKind) turnOpening {
	t.Helper()
	obs := observeTurnOpeningServed(t, kind)
	// Both id-bearing labels claim the same id SPACE, not merely a non-empty
	// string: the durable turn_m<n> a client addresses. A turn_<n> minted by
	// the AppWire projection is well-formed, non-empty and unaddressable, and
	// that is precisely what reached production (katas 7vmd, 2f41).
	for _, id := range []string{obs.contentEventTurnID, obs.announcedTurnID} {
		if id != "" && !strings.HasPrefix(id, "turn_m") {
			t.Fatalf("EntryKind %d opened its turn under %q; a turn a client can address carries the "+
				"durable turn_m<n> name, not an id the projection minted for itself", kind, id)
		}
	}
	switch {
	case obs.contentEventTurnID != "":
		return opensOnItsContentEvent
	case obs.announcedTurnID != "":
		return opensOnTurnStarted
	}
	// The turn opened under no id on a session that had one to give, so the
	// only label left is the one that says no client can name it -- and that
	// claim has its own observable half.
	if refusal := namingRefusalOnASpawnedChild(t); refusal != turnNameUnserved {
		t.Fatalf("EntryKind %d opened an unnamed turn on a SERVED session, and the child shape it is "+
			"dispatched on refuses naming with %v rather than turnNameUnserved: this kind's turns are "+
			"unaddressable for a reason no label describes", kind, refusal)
	}
	return unservedSoUnaddressable
}

// TestEveryTurnOpeningLabelMatchesTheKindsBehaviour is the oracle the table
// spent its first life without: it runs a turn of each kind and fails when the
// row claims something the turn did not do.
//
// The mandatory-claim audit above catches a kind nobody classified. This one
// catches a kind someone classified WRONG -- which is the failure that reached
// production (katas 7vmd, 2f41), since a turn opening under an id no mutation
// precondition accepts looks identical to a correctly labelled one until a
// client presses Steer, Send or Stop on it.
func TestEveryTurnOpeningLabelMatchesTheKindsBehaviour(t *testing.T) {
	t.Parallel()
	for kind := range entryKindCount {
		claimed, ok := entryKindTurnOpening[kind]
		if !ok {
			continue // TestEveryEntryKindDeclaresHowItsTurnOpens owns this failure.
		}
		// Keyed on the KIND, not on its label: a row moved to a probe-exempt
		// label without the matching entry here still gets probed, and fails.
		if kindsNothingDispatches[kind] {
			continue
		}
		observed := classifyTurnOpening(t, kind)
		if observed != claimed {
			t.Fatalf("EntryKind %d is labelled %q but its turn behaved as %q; correct the label, or the "+
				"kind's naming, so a client can address the turns it opens", kind, claimed, observed)
		}
	}
}

// TestOnlyTheUnobservableLabelIsExemptFromTheProbe pins the exemption list
// itself. Without it, the cheapest way to silence a failing probe is to exempt
// the label rather than fix the kind -- which puts the table straight back to
// claims with no oracle, one label at a time.
func TestOnlyTheUnobservableLabelIsExemptFromTheProbe(t *testing.T) {
	t.Parallel()
	for label := range validTurnOpenings {
		reason, exempt := probeExemptTurnOpenings[label]
		if exempt && label != noProductionProducer {
			t.Fatalf("turn opening %q is exempt from the behaviour probe (%q), but it describes a kind "+
				"something dispatches: probe it instead of exempting it", label, reason)
		}
		if !exempt && label == noProductionProducer {
			t.Fatalf("turn opening %q lost its probe exemption; a kind nothing dispatches runs no turn, "+
				"so the probe has nothing to observe (kata z5fm)", label)
		}
	}
}

// TestTheProbeExemptionNamesTheSameKindsAsTheTable closes the other half of the
// exemption. The audit skips a kind named in kindsNothingDispatches; the table
// says which kinds claim to have no producer. Letting those two drift is what
// makes an excused kind cheap: with the skip keyed on the label alone, moving a
// live kind's row to noProductionProducer silences its probe in one edit and
// says so nowhere.
func TestTheProbeExemptionNamesTheSameKindsAsTheTable(t *testing.T) {
	t.Parallel()
	for kind, opening := range entryKindTurnOpening {
		_, labelClaimsNoProducer := probeExemptTurnOpenings[opening]
		if labelClaimsNoProducer && !kindsNothingDispatches[kind] {
			t.Fatalf("EntryKind %d is labelled %q, which claims nothing dispatches it, but "+
				"kindsNothingDispatches does not name it: excusing a kind from the behaviour probe takes "+
				"both, so that it is a decision rather than a side effect of editing one row", kind, opening)
		}
		if !labelClaimsNoProducer && kindsNothingDispatches[kind] {
			t.Fatalf("EntryKind %d is excused from the behaviour probe but is labelled %q, which claims a "+
				"behaviour the probe can observe: probe it, or say why nothing dispatches it", kind, opening)
		}
	}
	for kind := range kindsNothingDispatches {
		if _, ok := entryKindTurnOpening[kind]; !ok {
			t.Fatalf("kindsNothingDispatches names EntryKind %d, which the table does not: a stale "+
				"exemption outlives the kind it was written for and silently excuses whatever takes "+
				"that number next", kind)
		}
	}
}

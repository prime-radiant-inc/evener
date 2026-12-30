package contextmgr

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// fakeStrategyHost is a minimal Host implementation that returns canned values
// and records Emit calls. It proves that context strategies operate through the
// Host seam without a real Session.
type fakeStrategyHost struct {
	stateDir string
	id       string
	profile  *provider.Profile
	emitted  []events.EventKind
	sideFx   int // number of WithResponseSideEffects invocations
}

func (h *fakeStrategyHost) Emit(kind events.EventKind, _ events.EventData) {
	h.emitted = append(h.emitted, kind)
}

func (h *fakeStrategyHost) WithResponseSideEffects(_ context.Context, fn func()) error {
	h.sideFx++
	fn()
	return nil
}

func (h *fakeStrategyHost) StateDir() string           { return h.stateDir }
func (h *fakeStrategyHost) ID() string                 { return h.id }
func (h *fakeStrategyHost) Profile() *provider.Profile { return h.profile }

var _ Host = (*fakeStrategyHost)(nil)

// TestSessionLogStrategy_OperatesWithFakeHost proves a strategy can be
// constructed from and drive its work through a fake strategyHost: the log
// path is built from the host's StateDir/ID, and AfterAction routes its
// summary side-effects through the host's WithResponseSideEffects + Emit.
func TestSessionLogStrategy_OperatesWithFakeHost(t *testing.T) {
	entry := sessionlog.SessionLogEntry{
		Action:  "shell",
		Summary: "Ran the tests; all passed.",
		Outcome: "success",
	}
	entryJSON, _ := json.Marshal(entry)

	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(_ llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := testOpenAIProfileWithContextWindow(1000)
	dir := t.TempDir()
	host := &fakeStrategyHost{
		stateDir: dir,
		id:       "FAKE-1",
		profile:  profile,
	}

	// Constructor accepts the fake host (not a real Session) and uses
	// StateDir/ID to build the log path.
	sls, err := NewSessionLogStrategy(NewManager(profile, client, newAuxCaller(client)), host)
	if err != nil {
		t.Fatalf("newSessionLogStrategy with fake host: %v", err)
	}

	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test ./..."}`),
				}},
			},
		}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "PASS", false)},
	}

	if err := sls.AfterAction(context.Background(), turns, client); err != nil {
		t.Fatalf("AfterAction: %v", err)
	}

	// Side-effects were routed through the host seam.
	if host.sideFx != 1 {
		t.Errorf("expected 1 WithResponseSideEffects call, got %d", host.sideFx)
	}
	if len(host.emitted) != 1 || host.emitted[0] != events.EventForkSummary {
		t.Errorf("expected one EventForkSummary emit, got %v", host.emitted)
	}
	// The log entry was persisted via the host-derived path (StateDir + ID).
	if got := sls.log.Len(); got != 1 {
		t.Fatalf("expected 1 log entry, got %d", got)
	}
	wantLog := filepath.Join(dir, "sessions", "FAKE-1.log.jsonl")
	if _, err := os.Stat(wantLog); err != nil {
		t.Errorf("expected log file at host-derived path %q: %v", wantLog, err)
	}
}

func TestSessionLogStrategy_AttentionResolutionDoesNotDisplaceRecentContext(t *testing.T) {
	entryJSON, _ := json.Marshal(sessionlog.SessionLogEntry{Action: "assistant", Summary: "ok", Outcome: "success"})
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(_ llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	profile := testOpenAIProfileWithContextWindow(1000)
	host := &fakeStrategyHost{stateDir: t.TempDir(), id: "marker-window", profile: profile}
	strategy, err := NewSessionLogStrategy(NewManager(profile, client, newAuxCaller(client)), host)
	if err != nil {
		t.Fatalf("NewSessionLogStrategy: %v", err)
	}
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("oldest visible recent evidence"))}
	for range 9 {
		history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("visible action")))
	}
	marker := schema.NewTurn(schema.TurnAttentionResolution, llm.System("private marker"))
	marker.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "private", Disposition: "consumed"}
	history = append(history, marker)

	if err := strategy.AfterAction(context.Background(), history, client); err != nil {
		t.Fatalf("AfterAction: %v", err)
	}
	prompt := adapter.lastReq.Messages[0].Text()
	if !strings.Contains(prompt, "oldest visible recent evidence") {
		t.Fatalf("private marker displaced visible recent evidence: %s", prompt)
	}
	if strings.Contains(prompt, "private marker") {
		t.Fatalf("private marker reached side provider: %s", prompt)
	}
}

// A session log the host's state directory holds but the strategy cannot read
// stops the strategy from being built: it never runs on a log it silently
// dropped. A directory where the log file belongs is unreadable at any size.
func TestStrategyConstructorsFailWhenTheSessionLogCannotBeRead(t *testing.T) {
	profile := testOpenAIProfileWithContextWindow(1000)
	client := llm.NewClient()
	stateDir := t.TempDir()
	if err := os.MkdirAll(schema.SessionLogPath(stateDir, "child"), 0o700); err != nil {
		t.Fatalf("create unreadable session log path: %v", err)
	}
	host := &fakeStrategyHost{stateDir: stateDir, id: "child", profile: profile}

	if _, err := NewSessionLogStrategy(NewManager(profile, client, newAuxCaller(client)), host); err == nil {
		t.Fatal("NewSessionLogStrategy succeeded on an unreadable session log")
	}
	if _, err := NewOODAStrategy(NewManager(profile, client, newAuxCaller(client)), host); err == nil {
		t.Fatal("NewOODAStrategy succeeded on an unreadable session log")
	}
}

// The fork summary is the action's result and the log append is best effort:
// an append that fails leaves the log unchanged and reaches the user as a
// warning, and the turn is not failed.
func TestSessionLogStrategy_AfterAction_AppendFailureIsAWarningNotAnError(t *testing.T) {
	entryJSON, _ := json.Marshal(sessionlog.SessionLogEntry{Action: "shell", Summary: "ran the tests", Outcome: "success"})
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	})
	profile := testOpenAIProfileWithContextWindow(1000)
	// A regular file where the state directory belongs: the log loads as empty
	// but nothing can be written under it.
	blockedStateDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blockedStateDir, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := &fakeStrategyHost{stateDir: blockedStateDir, id: "child", profile: profile}
	sls, err := NewSessionLogStrategy(NewManager(profile, client, newAuxCaller(client)), host)
	if err != nil {
		t.Fatalf("NewSessionLogStrategy: %v", err)
	}

	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("hello")},
	}
	if err := sls.AfterAction(context.Background(), turns, client); err != nil {
		t.Fatalf("a failed append must not fail the turn: %v", err)
	}
	if got := sls.log.Len(); got != 0 {
		t.Fatalf("log entries = %d after a failed append, want 0", got)
	}
	if !slices.Contains(host.emitted, events.EventWarning) {
		t.Fatalf("emitted events = %v, want a warning for the failed append", host.emitted)
	}
	if !slices.Contains(host.emitted, events.EventForkSummary) {
		t.Fatalf("emitted events = %v, want the fork summary to be announced", host.emitted)
	}
}

// What a strategy logged survives a restart: a strategy built later over the
// same host loads the log, and the OODA orientation it injects carries the
// logged action.
func TestOODAStrategy_SessionLogSurvivesARestart(t *testing.T) {
	const loggedSummary = "RESTART_SENTINEL ran the tests"
	entryJSON, _ := json.Marshal(sessionlog.SessionLogEntry{Action: "shell", Summary: loggedSummary, Outcome: "success"})
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	})
	profile := testOpenAIProfileWithContextWindow(1_000_000)
	host := &fakeStrategyHost{stateDir: t.TempDir(), id: "restart", profile: profile}

	first, err := NewOODAStrategy(NewManager(profile, client, newAuxCaller(client)), host)
	if err != nil {
		t.Fatalf("NewOODAStrategy: %v", err)
	}
	turns := []schema.Turn{{Kind: schema.TurnAssistant, Message: llm.Assistant("hello")}}
	if err := first.AfterAction(context.Background(), turns, client); err != nil {
		t.Fatalf("AfterAction: %v", err)
	}

	restarted, err := NewOODAStrategy(NewManager(profile, client, newAuxCaller(client)), host)
	if err != nil {
		t.Fatalf("restart NewOODAStrategy: %v", err)
	}
	if got := restarted.log.Len(); got != 1 {
		t.Fatalf("restarted log entries = %d, want 1", got)
	}
	history := []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("continue")}}
	if err := restarted.ManageContext(context.Background(), &history, 0, func(events.EventKind, events.EventData) {}); err != nil {
		t.Fatalf("ManageContext: %v", err)
	}
	orientation := markerTexts(history, "[SESSION ORIENTATION]")
	if len(orientation) != 1 || !strings.Contains(orientation[0], loggedSummary) {
		t.Fatalf("orientation after restart = %q, want one turn carrying the logged action", orientation)
	}
}

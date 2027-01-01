package agent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// w3init_failInitEnv wraps a real execution environment but forces Initialize to
// fail, exercising the env-initialize guard in NewSession and
// RestoreSessionFromMetaWithConfig. All other interface methods are promoted from
// the embedded value, so the wrapper is only ever exercised at Initialize.
type w3init_failInitEnv struct {
	execenv.ExecutionEnvironment
}

func (w3init_failInitEnv) Initialize() error { return errors.New("w3init boom initialize") }

// w3init_restoreClient builds a client with the default openai fake adapter.
func w3init_restoreClient() *llm.Client {
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	return c
}

// w3init_badToolStrategy is a context strategy whose Tools() advertises a tool
// with an empty (invalid) name, so the registry rejects it. It drives the
// strategy-tool registration error arm in NewSession.
type w3init_badToolStrategy struct{}

func (w3init_badToolStrategy) Name() string { return "w3init-bad-tool" }

func (w3init_badToolStrategy) Tools() []tool.RegisteredTool {
	return []tool.RegisteredTool{{
		Definition: llm.ToolDefinition{Name: ""},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}}
}

func (w3init_badToolStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return nil
}

func (w3init_badToolStrategy) AfterAction(context.Context, []schema.Turn, *llm.Client) error {
	return nil
}

// TestNewSession_NilArgGuards covers the nil client/profile/env guards.
func TestNewSession_NilArgGuards(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	if _, err := NewSession(nil, profile, env, SessionConfig{}); err == nil || !strings.Contains(err.Error(), "llm client is nil") {
		t.Fatalf("nil client err = %v", err)
	}
	if _, err := NewSession(client, nil, env, SessionConfig{}); err == nil || !strings.Contains(err.Error(), "profile is nil") {
		t.Fatalf("nil profile err = %v", err)
	}
	if _, err := NewSession(client, profile, nil, SessionConfig{}); err == nil || !strings.Contains(err.Error(), "execution environment is nil") {
		t.Fatalf("nil env err = %v", err)
	}
}

// TestNewSession_InvalidReasoningEffort covers the reasoning_effort
// vocabulary guard: an unknown level fails NewSession before any session
// state is created, naming the bad value and the vocabulary.
func TestNewSession_InvalidReasoningEffort(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	sess, err := NewSession(client, profile, env, SessionConfig{ReasoningEffort: "ultra"})
	if err == nil {
		t.Fatalf("NewSession(reasoning_effort=ultra) err = nil, want error")
	}
	if !strings.Contains(err.Error(), "ultra") {
		t.Fatalf("err = %v, want it to name the invalid value %q", err, "ultra")
	}
	for _, lvl := range llm.ReasoningEffortVocabulary() {
		if !strings.Contains(err.Error(), lvl) {
			t.Fatalf("err = %v, want it to name vocabulary level %q", err, lvl)
		}
	}
	if sess != nil {
		t.Fatalf("NewSession(reasoning_effort=ultra) returned a non-nil session, want nil")
	}
}

// TestNewSession_EnvInitializeError covers the env.Initialize failure arm.
func TestNewSession_EnvInitializeError(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	env := w3init_failInitEnv{execenv.NewLocalExecutionEnvironment(t.TempDir())}

	_, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{})
	if err == nil || !strings.Contains(err.Error(), "env initialize") {
		t.Fatalf("err = %v, want env initialize error", err)
	}
}

// TestNewSession_StrategyToolRegisterError covers the arm where a context
// strategy advertises a tool the registry rejects.
func TestNewSession_StrategyToolRegisterError(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: w3init_badToolStrategy{}},
	}
	_, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err == nil || !strings.Contains(err.Error(), "register strategy tool") {
		t.Fatalf("err = %v, want register strategy tool error", err)
	}
}

// TestNewSession_SystemPromptFileReadError covers the initSessionState arm
// that reads a system prompt override file for a root (depth 0) session.
func TestNewSession_SystemPromptFileReadError(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	missing := filepath.Join(t.TempDir(), "does-not-exist.md")
	cfg := SessionConfig{MaxSubagentDepth: 1, SystemPromptFile: missing}

	_, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err == nil || !strings.Contains(err.Error(), "reading system prompt override") {
		t.Fatalf("err = %v, want system prompt override read error", err)
	}
}

// TestS2Cov_RestoreSession_NilArgGuards covers the nil client/profile/env guards
// in RestoreSessionFromMetaWithConfig.
func TestS2Cov_RestoreSession_NilArgGuards(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	meta := schema.SessionMeta{ID: "01RESTOREGUARD0000000001", ProfileID: "openai", Model: "gpt-5.2"}

	if _, err := RestoreSessionFromMetaWithConfig(nil, profile, env, meta, RestoreSessionConfig{}); err == nil || !strings.Contains(err.Error(), "llm client is nil") {
		t.Fatalf("nil client err = %v", err)
	}
	if _, err := RestoreSessionFromMetaWithConfig(client, nil, env, meta, RestoreSessionConfig{}); err == nil || !strings.Contains(err.Error(), "profile is nil") {
		t.Fatalf("nil profile err = %v", err)
	}
	if _, err := RestoreSessionFromMetaWithConfig(client, profile, nil, meta, RestoreSessionConfig{}); err == nil || !strings.Contains(err.Error(), "execution environment is nil") {
		t.Fatalf("nil env err = %v", err)
	}
}

// TestW3Init_Restore_RejectsUnsafeMetaID is a kata 1gc4 sibling site:
// RestoreSessionFromMetaWithConfig takes meta from the caller, not from a
// load it performs itself, and joins meta.ID into a transcript path further
// down (both the fresh-transcript-create and the resume-transcript-open
// arms) before anything else in this function would validate it. A
// traversal-shaped ID must be refused up front rather than reaching either
// join.
func TestW3Init_Restore_RejectsUnsafeMetaID(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	meta := schema.SessionMeta{ID: "../escaped", ProfileID: "openai", Model: "gpt-5.2"}

	_, err := RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{StateDir: t.TempDir()})
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("RestoreSessionFromMetaWithConfig(meta.ID=%q) error = %v, want schema.ErrInvalidSessionID", meta.ID, err)
	}
}

// TestW3Init_Restore_EnvInitializeError covers the env.Initialize failure arm of
// RestoreSessionFromMetaWithConfig.
func TestW3Init_Restore_EnvInitializeError(t *testing.T) {
	t.Parallel()
	env := w3init_failInitEnv{execenv.NewLocalExecutionEnvironment(t.TempDir())}
	meta := schema.SessionMeta{ID: "01W3RESTOREENVINIT0000001", ProfileID: "openai", Model: "gpt-5.2"}

	_, err := RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{})
	if err == nil || !strings.Contains(err.Error(), "env initialize") {
		t.Fatalf("err = %v, want env initialize error", err)
	}
}

// TestW3Init_Restore_CorruptJobJournalFailsRestore proves a corrupt job journal
// fails the restore before either resource authority opens it.
func TestW3Init_Restore_CorruptJobJournalFailsRestore(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3RESTOREJOBMGR00000001"
	path := s1cov_writeJobLog(t, stateDir, id)
	s1cov_corruptJobLog(t, path)
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}

	_, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil {
		t.Fatal("restore of a corrupt job journal succeeded")
	}
}

// TestW3Init_Restore_InitSessionStateError covers the initSessionState failure arm
// via a persisted system-prompt override pointing at a missing file.
func TestW3Init_Restore_InitSessionStateError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3RESTOREINITSTATE00001"
	missing := filepath.Join(t.TempDir(), "missing-prompt.md")
	snap := SessionConfig{SystemPromptFile: missing}.toSnapshot()
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	_, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil || !strings.Contains(err.Error(), "reading system prompt override") {
		t.Fatalf("err = %v, want system prompt override read error", err)
	}
}

// TestW3Init_Restore_SelectStrategyError covers the strategy-selection failure arm
// via an unknown persisted context strategy.
func TestW3Init_Restore_SelectStrategyError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3RESTORESTRATEGY000001"
	snap := SessionConfig{ContextStrategy: "w3init-bogus-strategy"}.toSnapshot()
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	_, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil || !strings.Contains(err.Error(), "unknown context strategy") {
		t.Fatalf("err = %v, want unknown context strategy error", err)
	}
}

// A persisted cache-read count of zero means the provider reported none, which
// the usage record keeps as nil rather than a pointer to zero.
func TestCacheReadPtr_ZeroIsUnreported(t *testing.T) {
	t.Parallel()
	if got := cacheReadPtr(0); got != nil {
		t.Fatalf("cacheReadPtr(0) = %d, want nil", *got)
	}
	got := cacheReadPtr(7)
	if got == nil || *got != 7 {
		t.Fatalf("cacheReadPtr(7) = %v, want a pointer to 7", got)
	}
}

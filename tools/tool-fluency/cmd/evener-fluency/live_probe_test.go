package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
)

// endTurnAdapter answers every request with a communicate call that ends the
// turn, so a live session finishes its first input without a provider.
type endTurnAdapter struct{}

func (endTurnAdapter) Name() string { return "openai" }
func (endTurnAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	call := llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
		ID: "call_communicate", Name: "communicate", Arguments: json.RawMessage(`{"content":"done","next":"send_and_end_turn"}`),
	}}
	return llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{call}},
		Finish:  llm.FinishReason{Reason: llm.FinishReasonToolCalls},
	}, nil
}
func (endTurnAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func useEndTurnClient(t *testing.T) {
	t.Helper()
	old := runnerLoadClient
	t.Cleanup(func() { runnerLoadClient = old })
	client := llm.NewClient()
	client.Register(endTurnAdapter{})
	runnerLoadClient = func(string) (*llm.Client, error) { return client, nil }
}

// TestRunLiveProbeKeepsListeningForThePostTurnWait: a live probe with a
// post-turn wait stays in the kick loop until the wait expires, so a delayed
// continuation or notification still reaches the session.
func TestRunLiveProbeKeepsListeningForThePostTurnWait(t *testing.T) {
	t.Setenv(envvars.XDGConfigHome.Name, t.TempDir())
	useEndTurnClient(t)
	const wait = 300 * time.Millisecond
	res := probeResult{StateDir: filepath.Join(t.TempDir(), "state"), WorkDir: t.TempDir()}
	var stdout, stderr bytes.Buffer
	start := time.Now()
	err := runLiveProbe(context.Background(), runConfig{model: "openai/m", reasoningEffort: "low", sandbox: "off", postTurnWait: wait}, probeFile{Prompt: "hello"}, &res, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLiveProbe = %v", err)
	}
	if elapsed := time.Since(start); elapsed < wait {
		t.Fatalf("runLiveProbe returned after %v, before the %v post-turn wait", elapsed, wait)
	}
	if res.SessionID == "" {
		t.Fatal("result has no session id")
	}
	if !strings.Contains(stdout.String(), "done") {
		t.Fatalf("stdout = %q, want the session's final output", stdout.String())
	}
}

// TestRunLiveProbeWithoutAPostTurnWaitEndsWithTheTurn: no wait means no kick
// loop, so the probe returns as soon as the first input is processed.
func TestRunLiveProbeWithoutAPostTurnWaitEndsWithTheTurn(t *testing.T) {
	t.Setenv(envvars.XDGConfigHome.Name, t.TempDir())
	useEndTurnClient(t)
	res := probeResult{StateDir: filepath.Join(t.TempDir(), "state"), WorkDir: t.TempDir()}
	var stdout, stderr bytes.Buffer
	if err := runLiveProbe(context.Background(), runConfig{model: "openai/m", reasoningEffort: "low", sandbox: "off"}, probeFile{Prompt: "hello"}, &res, &stdout, &stderr); err != nil {
		t.Fatalf("runLiveProbe = %v", err)
	}
	if !strings.Contains(stdout.String(), "done") {
		t.Fatalf("stdout = %q, want the session's final output", stdout.String())
	}
}

// TestRunLiveProbeRejectsAnUnusableSetup: every setup failure returns an error
// before the probe's session starts, so the run is recorded as failed rather
// than as a pass with no output.
func TestRunLiveProbeRejectsAnUnusableSetup(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	mustWrite(t, notADir, "x")
	cases := []struct {
		name  string
		cfg   runConfig
		setup func(t *testing.T)
	}{
		{name: "config home is a file", cfg: runConfig{model: "openai/m"}, setup: func(t *testing.T) {
			t.Setenv(envvars.XDGConfigHome.Name, notADir)
		}},
		{name: "model is not provider/model", cfg: runConfig{model: "bad"}},
		{name: "provider is not registered", cfg: runConfig{model: "missing/m"}},
		{name: "fast cheap provider is not registered", cfg: runConfig{model: "openai/m", fastCheapModel: "missing/cheap"}},
		{name: "reasoning effort is invalid", cfg: runConfig{model: "openai/m", reasoningEffort: "invalid"}},
		{name: "client cannot load", cfg: runConfig{model: "openai/m"}, setup: func(t *testing.T) {
			runnerLoadClient = func(string) (*llm.Client, error) { return nil, errors.New("no client") }
		}},
		{name: "api log cannot attach", cfg: runConfig{model: "openai/m"}, setup: func(t *testing.T) {
			old := runnerAttachAPILogger
			t.Cleanup(func() { runnerAttachAPILogger = old })
			runnerAttachAPILogger = func(*llm.Client, string, io.Writer, ...string) (func() error, error) {
				return nil, errors.New("no log")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envvars.XDGConfigHome.Name, t.TempDir())
			useEndTurnClient(t)
			if tc.setup != nil {
				tc.setup(t)
			}
			cfg := tc.cfg
			if cfg.reasoningEffort == "" {
				cfg.reasoningEffort = "low"
			}
			cfg.sandbox = "off"
			res := probeResult{StateDir: filepath.Join(t.TempDir(), "state"), WorkDir: t.TempDir()}
			if err := runLiveProbe(context.Background(), cfg, probeFile{Prompt: "hello"}, &res, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
				t.Fatal("runLiveProbe returned nil for an unusable setup")
			}
			if res.SessionID != "" {
				t.Fatalf("a session %q started despite the failed setup", res.SessionID)
			}
		})
	}
}

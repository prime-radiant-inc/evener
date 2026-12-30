package cmdutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
)

type loggingTestAdapter struct{}

func (loggingTestAdapter) Name() string { return "test" }

func (loggingTestAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	attempt := llm.BeginAPIAttempt(ctx, llm.APIAttemptMeta{
		ProviderInstance: "test", RequestModel: req.Model, Method: http.MethodPost,
		Endpoint: "https://example.test/v1/responses", RequestBody: []byte(`{"input":"hi"}`), StartedAt: startedAt,
	})
	resp := llm.Response{
		Provider: req.Provider, Model: req.Model, Message: llm.Assistant("ok"),
		Finish: llm.FinishReason{Reason: llm.FinishReasonStop},
		Usage:  llm.Usage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5},
	}
	attempt.Complete(llm.APIAttemptResult{
		StatusCode: http.StatusOK, ResponseBody: []byte(`{"output":"ok"}`), Response: &resp,
		Outcome: apilog.AttemptSuccess, FinishedAt: startedAt.Add(time.Millisecond),
	})
	return resp, nil
}

func (loggingTestAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}

func newLoggingTestClient() *llm.Client {
	client := llm.NewClient()
	client.Register(loggingTestAdapter{})
	return client
}

func completeLoggedRequest(t *testing.T, client *llm.Client, sessionID string) {
	t.Helper()
	_, err := client.Complete(llm.WithAPILogContext(context.Background(), sessionID), llm.Request{
		Provider: "test",
		Model:    "m",
		Messages: []llm.Message{llm.User("hi")},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
}

func TestAttachAPILoggerWritesAPIJSONL(t *testing.T) {
	dir := t.TempDir()
	client := newLoggingTestClient()

	closeLog, err := AttachAPILogger(client, dir, nil)
	if err != nil {
		t.Fatalf("AttachAPILogger: %v", err)
	}
	apiPath := filepath.Join(dir, "sessions", "sess-1.api.jsonl")
	if _, err := os.Stat(apiPath); !os.IsNotExist(err) {
		t.Fatalf("fresh session API log opened before first append: %v", err)
	}

	completeLoggedRequest(t, client, "sess-1")
	if err := closeLog(); err != nil {
		t.Fatalf("closeLog: %v", err)
	}

	f, err := os.Open(apiPath)
	if err != nil {
		t.Fatalf("open sessions/sess-1.api.jsonl: %v", err)
	}
	defer f.Close()
	decoder := apilog.NewDecoder(f, 1<<20)
	first, err := decoder.Next()
	if err != nil {
		t.Fatalf("decode attempt: %v", err)
	}
	attempt, ok := first.(apilog.APIAttemptRecord)
	if !ok || attempt.Request.Endpoint != "https://example.test/v1/responses" || attempt.Request.Body.Data != `{"input":"hi"}` {
		t.Fatalf("attempt = %+v", first)
	}
	second, err := decoder.Next()
	if err != nil {
		t.Fatalf("decode settlement: %v", err)
	}
	settlement, ok := second.(apilog.APIAttemptGroupSettlement)
	if !ok || settlement.AttemptGroupID != attempt.AttemptGroupID || settlement.FinalAttemptCount != 1 {
		t.Fatalf("settlement = %+v", second)
	}
	if tail, err := decoder.Next(); tail != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("tail = (%T, %v)", tail, err)
	}
	// The project-level api.jsonl is frozen: never written by new sessions.
	if _, err := os.Stat(filepath.Join(dir, "api.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("project-level api.jsonl was written (stat err=%v)", err)
	}
}

func TestAttachAPILoggerErrors(t *testing.T) {
	tests := []struct {
		name           string
		stateDir       func(t *testing.T) string
		resumed        []string
		warnings       bool
		wantContains   []string
		wantCloseNil   bool
		wantNoWarnings bool
	}{
		{
			name:         "too many resumed session IDs",
			stateDir:     func(t *testing.T) string { return t.TempDir() },
			resumed:      []string{"sess-1", "sess-2"},
			wantContains: []string{"at most one"},
		},
		{
			name: "unusable path",
			stateDir: func(t *testing.T) string {
				stateFile := filepath.Join(t.TempDir(), "notadir")
				if err := os.WriteFile(stateFile, []byte("x"), 0o600); err != nil {
					t.Fatalf("seed: %v", err)
				}
				return stateFile
			},
			warnings:       true,
			wantContains:   []string{"canonical API log"},
			wantCloseNil:   true,
			wantNoWarnings: true,
		},
		{
			name: "running resumed session",
			stateDir: func(t *testing.T) string {
				stateDir := t.TempDir()
				apiPath := filepath.Join(stateDir, "sessions", "sess-running.api.jsonl")
				owner, err := llm.NewAPILogger(apiPath)
				if err != nil {
					t.Fatalf("NewAPILogger owner: %v", err)
				}
				t.Cleanup(func() { _ = owner.Close() })
				return stateDir
			},
			resumed:      []string{"sess-running"},
			wantContains: []string{"already running", "send work", "fork"},
			wantCloseNil: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var warnings bytes.Buffer
			var warningsWriter io.Writer
			if tt.warnings {
				warningsWriter = &warnings
			}
			closeFn, err := AttachAPILogger(llm.NewClient(), tt.stateDir(t), warningsWriter, tt.resumed...)
			if err == nil {
				if closeFn != nil {
					_ = closeFn()
				}
				t.Fatal("AttachAPILogger succeeded when it should fail")
			}
			if tt.wantCloseNil && closeFn != nil {
				t.Fatal("AttachAPILogger returned a closer after initialization failed")
			}
			for _, part := range tt.wantContains {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("error = %q, want %q", err, part)
				}
			}
			if tt.wantNoWarnings && warnings.Len() != 0 {
				t.Fatalf("warnings = %q, want failure returned to the process", warnings.String())
			}
		})
	}
}

func TestAttachSessionAPILoggerCases(t *testing.T) {
	tests := []struct {
		name           string
		recordAttempts bool
		sessionID      string
		withWarnings   bool
		wantEmptyFile  bool
	}{
		{name: "ownership only discards records", sessionID: "sess-1", wantEmptyFile: true},
		{name: "records with failure observer warnings", recordAttempts: true, sessionID: "sess-warn", withWarnings: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			client := newLoggingTestClient()
			var warnings strings.Builder
			var warningsWriter io.Writer
			if tt.withWarnings {
				warningsWriter = &warnings
			}
			reserve, closeLog, err := AttachSessionAPILogger(client, dir, warningsWriter, tt.recordAttempts)
			if err != nil {
				t.Fatalf("AttachSessionAPILogger: %v", err)
			}
			if err := reserve(tt.sessionID); err != nil {
				t.Fatalf("reserve: %v", err)
			}
			completeLoggedRequest(t, client, tt.sessionID)
			if err := closeLog(); err != nil {
				t.Fatalf("closeLog: %v", err)
			}
			if tt.wantEmptyFile {
				info, err := os.Stat(filepath.Join(dir, "sessions", tt.sessionID+".api.jsonl"))
				if err != nil {
					t.Fatalf("ownership API log not created by reserve: %v", err)
				}
				if info.Size() != 0 {
					t.Fatalf("ownership API log size = %d, want 0 (records must be discarded)", info.Size())
				}
			}
		})
	}
}

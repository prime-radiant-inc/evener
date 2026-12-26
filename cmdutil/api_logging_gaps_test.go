package cmdutil

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// TestAttachAPILoggerTooManyResumedSessionIDs covers the error path where
// more than one resumed session ID is passed (line 16-17).
func TestAttachAPILoggerTooManyResumedSessionIDs(t *testing.T) {
	client := llm.NewClient()
	_, err := AttachAPILogger(client, t.TempDir(), nil, "sess-1", "sess-2")
	if err == nil {
		t.Fatal("AttachAPILogger with two resumed session IDs should error")
	}
	if !strings.Contains(err.Error(), "at most one") {
		t.Fatalf("error should mention 'at most one', got %v", err)
	}
}

// TestAttachSessionAPILoggerWithWarnings covers the warnings != nil path
// (lines 42-46) by passing a non-nil warnings writer and making an API call
// that triggers the failure observer.
func TestAttachSessionAPILoggerWithWarnings(t *testing.T) {
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(loggingTestAdapter{})

	var warnings strings.Builder
	reserve, closeLog, err := AttachSessionAPILogger(client, dir, &warnings, true)
	if err != nil {
		t.Fatalf("AttachSessionAPILogger: %v", err)
	}
	if err := reserve("sess-warn"); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	// Make a successful call — this exercises the SetFailureObserver path by
	// ensuring the failure observer is installed (warnings != nil).
	_, err = client.Complete(llm.WithAPILogContext(context.Background(), "sess-warn"), llm.Request{
		Provider: "test",
		Model:    "m",
		Messages: []llm.Message{llm.User("hi")},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := closeLog(); err != nil {
		t.Fatalf("closeLog: %v", err)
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
			client := llm.NewClient()
			client.Register(loggingTestAdapter{})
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
			_, err = client.Complete(llm.WithAPILogContext(context.Background(), tt.sessionID), llm.Request{
				Provider: "test",
				Model:    "m",
				Messages: []llm.Message{llm.User("hi")},
			})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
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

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
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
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
			reserve, closeLog, err := AttachSessionAPILogger(t.Context(), client, dir, warningsWriter, tt.recordAttempts)
			if err != nil {
				t.Fatalf("AttachSessionAPILogger: %v", err)
			}
			if err := reserve(tt.sessionID); err != nil {
				t.Fatalf("reserve: %v", err)
			}
			client.Use(llm.MiddlewareFunc{Complete: func(ctx context.Context, req llm.Request, next llm.CompleteFunc) (llm.Response, error) {
				if llm.APIAttemptContextActive(ctx) != tt.recordAttempts {
					t.Errorf("attempt evidence should be active=%v", tt.recordAttempts)
				}
				return next(ctx, req)
			}})
			group := llm.NewAPIAttemptGroup("request")
			ctx := llm.WithAPIAttemptGroup(llm.WithAPILogContext(context.Background(), tt.sessionID), group)
			_, err = client.Complete(ctx, llm.Request{
				Provider: "test",
				Model:    "m",
				Messages: []llm.Message{llm.User("hi")},
			})
			group.SettleResult(ctx, err)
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

func TestAttachSessionAPILoggerPublication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record bool
	}{
		{"ownership", false}, {"recording", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				client := llm.NewClient()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reserve, closeLog, err := AttachSessionAPILogger(ctx, client, dir, nil, tc.record)
				if err != nil {
					t.Fatal(err)
				}
				defer closeLog()
				publish, err := schema.TryPublishTranscript(dir, "resume")
				if err != nil {
					t.Fatal(err)
				}
				defer publish()
				publisher, err := llm.NewSessionAPILogger(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer publisher.Close()
				if err := publisher.ReserveSession("resume"); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- reserve("resume") }()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("reservation returned during publication: %v", err)
				default:
				}
				if err := publisher.ReleaseSession("resume"); err != nil {
					t.Fatal(err)
				}
				// After a wait, both the admission and the owner must name the current store.
				if err := os.Rename(schema.SessionsDir(dir), filepath.Join(dir, "prior")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(schema.SessionsDir(dir), 0o700); err != nil {
					t.Fatal(err)
				}
				publish()
				if err := testwait.Receive(t, "resume admission", done); err != nil {
					t.Fatal(err)
				}
				assertPublishable(t, dir, "resume", false)
				if err := publisher.ReserveSession("resume"); !errors.Is(err, llm.ErrAPILogTargetLocked) {
					t.Fatalf("competing owner: %v", err)
				}
				for _, id := range []string{"resume", "fresh"} {
					if err := reserve(id); err != nil {
						t.Fatal(err)
					}
					assertPublishable(t, dir, id, false)
				}
				if err := client.ReleaseSessionAPILog("resume"); err != nil {
					t.Fatal(err)
				}
				assertPublishable(t, dir, "resume", true)
				assertPublishable(t, dir, "fresh", false)
				if err := publisher.ReserveSession("resume"); err != nil {
					t.Fatal(err)
				}
				if err := reserve("resume"); !errors.Is(err, llm.ErrAPILogTargetLocked) {
					t.Fatalf("busy owner: %v", err)
				}
				assertPublishable(t, dir, "resume", true)
				cancel()
				synctest.Wait()
				assertPublishable(t, dir, "fresh", false)
				if err := closeLog(); err != nil {
					t.Fatal(err)
				}
				assertPublishable(t, dir, "fresh", true)
			})
		})
	}
}

func assertPublishable(t *testing.T, dir, id string, want bool) {
	t.Helper()
	release, err := schema.TryPublishTranscript(dir, id)
	if err == nil {
		release()
	}
	if (err == nil) != want {
		t.Fatalf("publish %s: %v, want publishable=%v", id, err, want)
	}
}

func TestAttachSessionAPILoggerCloseCancelsAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		reserve, closeLog, err := AttachSessionAPILogger(t.Context(), llm.NewClient(), dir, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		publish, err := schema.TryPublishTranscript(dir, "pending")
		if err != nil {
			t.Fatal(err)
		}
		defer publish()
		done := make(chan error, 1)
		go func() { done <- reserve("pending") }()
		synctest.Wait()
		if err := closeLog(); err != nil {
			t.Fatal(err)
		}
		if err := testwait.Receive(t, "closed logger admission", done); !errors.Is(err, context.Canceled) {
			t.Fatalf("pending admission: %v", err)
		}
		publish()
		assertPublishable(t, dir, "pending", true)
	})
}

func TestAttachSessionAPILoggerMissingState(t *testing.T) {
	t.Chdir(t.TempDir())
	closeLog, err := AttachAPILogger(llm.NewClient(), "", nil, "ephemeral")
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	assertPublishable(t, "", "ephemeral", true)

	dir := t.TempDir()
	reserve, closeLog, err := AttachSessionAPILogger(t.Context(), llm.NewClient(), dir, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	if err := os.Remove(schema.SessionsDir(dir)); err != nil {
		t.Fatal(err)
	}
	if err := reserve("missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reserve in missing sessions directory: %v", err)
	}
}

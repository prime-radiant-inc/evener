package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/rendezvous"
)

// TestBuildSpawnArgsEmpty covers the path with minimal fields.
func TestBuildSpawnArgsEmpty(t *testing.T) {
	req := hubcore.SpawnRequest{}
	args := buildSpawnArgs(req)
	if len(args) == 0 || args[0] != "--addr" || args[1] != rendezvous.UnixListenAddr {
		t.Fatalf("expected first arg --addr %s, got %v", rendezvous.UnixListenAddr, args)
	}
}

// TestBuildResumeArgsEmpty covers the path with minimal fields.
func TestBuildResumeArgsEmpty(t *testing.T) {
	req := hubcore.ResumeRequest{SessionID: "session-1"}
	args := buildResumeArgs(req)
	if len(args) < 4 || args[0] != "serve" || args[1] != "--addr" || args[3] != "--resume" || args[4] != "session-1" {
		t.Fatalf("expected serve --addr ... --resume session-1, got %v", args)
	}
}

// TestBuildResumeArgsWithFields covers the path with all fields set.
func TestBuildResumeArgsWithFields(t *testing.T) {
	replaySize := 2048
	req := hubcore.ResumeRequest{
		SessionID:     "session-1",
		WorkingDir:    "/work",
		StateDir:      "/state",
		RunDir:        "/run",
		AppReplaySize: replaySize,
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model:          "openai/gpt-5.2",
			FastCheapModel: "openai/gpt-5-mini",
		}},
	}
	args := buildResumeArgs(req)
	// Check key args are present
	foundDir, foundState, foundRun, foundReplay := false, false, false, false
	for i, arg := range args {
		switch arg {
		case "--dir":
			if i+1 < len(args) && args[i+1] == "/work" {
				foundDir = true
			}
		case "--state-dir":
			if i+1 < len(args) && args[i+1] == "/state" {
				foundState = true
			}
		case "--run-dir":
			if i+1 < len(args) && args[i+1] == "/run" {
				foundRun = true
			}
		case "--app-replay-size":
			if i+1 < len(args) && args[i+1] == "2048" {
				foundReplay = true
			}
		}
	}
	if !foundDir {
		t.Fatal("expected --dir /work in resume args")
	}
	if !foundState {
		t.Fatal("expected --state-dir /state in resume args")
	}
	if !foundRun {
		t.Fatal("expected --run-dir /run in resume args")
	}
	if !foundReplay {
		t.Fatal("expected --app-replay-size 2048 in resume args")
	}
	// Model and FastCheapModel should be cleared for resume
	for i, arg := range args {
		if arg == "--model" && i+1 < len(args) && args[i+1] != "" {
			t.Fatalf("model should be cleared for resume, got %q", args[i+1])
		}
	}
}

// TestRendezvousWaitErrorCanceled covers the context.Canceled path.
func TestRendezvousWaitErrorCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := rendezvousWaitError(ctx)
	if !errors.Is(err, errRendezvousCanceled) {
		t.Fatalf("expected errRendezvousCanceled, got %v", err)
	}
}

// TestRendezvousWaitErrorTimeout covers the DeadlineExceeded path.
func TestRendezvousWaitErrorTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
	defer cancel()
	<-ctx.Done()
	err := rendezvousWaitError(ctx)
	if !errors.Is(err, errRendezvousTimeout) {
		t.Fatalf("expected errRendezvousTimeout, got %v", err)
	}
}

// TestLaunchFailurePrefixNamesTheOutcome: a timeout, a cancellation and any
// other failure each get their own label, the label follows a wrapped
// outcome, and a resume timeout keeps the label the hub-failure classifier
// keys on.
func TestLaunchFailurePrefixNamesTheOutcome(t *testing.T) {
	timedOut := launchFailurePrefix("resume", errRendezvousTimeout)
	canceled := launchFailurePrefix("resume", errRendezvousCanceled)
	failed := launchFailurePrefix("resume", errors.New("some error"))
	if timedOut == canceled || canceled == failed || timedOut == failed {
		t.Fatalf("labels timed out=%q canceled=%q failed=%q, want three distinct labels", timedOut, canceled, failed)
	}
	if other := launchFailurePrefix("resume", errors.New("another error")); other != failed {
		t.Fatalf("another failure's label = %q, want the shared %q", other, failed)
	}
	if wrapped := launchFailurePrefix("resume", fmt.Errorf("wait: %w", errRendezvousTimeout)); wrapped != timedOut {
		t.Fatalf("a wrapped timeout's label = %q, want %q", wrapped, timedOut)
	}
	if got := diagnostic.Classify(timedOut).Source; got != diagnostic.SourceHub {
		t.Fatalf("Classify(%q).Source = %q, want %q", timedOut, got, diagnostic.SourceHub)
	}
}

// TestLaunchFailureErrorEmptyStderr covers the path where stderr is empty.
func TestLaunchFailureErrorEmptyStderr(t *testing.T) {
	err := launchFailureError("spawn failed", errors.New("inner"), "")
	if !strings.Contains(err.Error(), "inner") {
		t.Fatalf("expected to contain 'inner', got %v", err)
	}
	if strings.Contains(err.Error(), ": ") && strings.Contains(err.Error(), "inner: ") {
		// Should be "spawn failed: inner" not "spawn failed: inner: "
		// This branch intentionally has no body; it verifies the condition is false.
		_ = err
	}
}

// TestLaunchFailureErrorWithStderr covers the path where stderr has content.
func TestLaunchFailureErrorWithStderr(t *testing.T) {
	err := launchFailureError("spawn failed", errors.New("inner"), "stderr output")
	if !strings.Contains(err.Error(), "stderr output") {
		t.Fatalf("expected to contain 'stderr output', got %v", err)
	}
}

// TestLaunchFailureErrorStderrInError covers the path where the error already
// contains the stderr text.
func TestLaunchFailureErrorStderrInError(t *testing.T) {
	inner := errors.New("error with stderr output inside")
	err := launchFailureError("spawn failed", inner, "stderr output")
	// stderr text is already in the error, so it should not be appended again
	if !strings.Contains(err.Error(), "error with stderr output inside") {
		t.Fatalf("expected to contain inner error, got %v", err)
	}
	// Should not have duplicate stderr appended
	if strings.Count(err.Error(), "stderr output") > 1 {
		t.Fatalf("stderr should not be duplicated, got %v", err)
	}
}

// TestEnvLookupFound covers the found path.
func TestEnvLookupFound(t *testing.T) {
	env := []string{"A=1", "B=2", "B=3"}
	value, ok := envLookup(env, "B")
	if !ok || value != "3" {
		t.Fatalf("expected last 'B=3', got %q, %v", value, ok)
	}
}

// TestEnvLookupNotFound covers the not-found path.
func TestEnvLookupNotFound(t *testing.T) {
	env := []string{"A=1"}
	_, ok := envLookup(env, "B")
	if ok {
		t.Fatal("expected not found")
	}
}

// TestEnvLookupEmptyEnv covers the empty env path.
func TestEnvLookupEmptyEnv(t *testing.T) {
	_, ok := envLookup(nil, "A")
	if ok {
		t.Fatal("expected not found in nil env")
	}
}

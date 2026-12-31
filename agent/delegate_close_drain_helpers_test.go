package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/execsupport/shellquote"
)

const closeDrainCascadeBudget = 10 * time.Second

// Only the publication window has ended. The parent stays live for teardown.
func expiredPublicationCutoff(parent context.Context) context.Context {
	cutoff, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	cancel()
	return cutoff
}

func armPartialHookWrite(t *testing.T, s *Session) {
	t.Helper()
	attachEnvironmentPoisoningWrite(t, s,
		errors.New("injected partial transcript write"),
		errors.New("injected transcript rollback failure"))
}

// Count actual command invocations independently of event delivery. Callers
// that dispatch asynchronously must join the hooks before reading the count.
func newCountingNotificationHook(t *testing.T) (*hooks.Runner, func() int) {
	t.Helper()
	dispatchLog := filepath.Join(t.TempDir(), "hook-dispatches")
	runner := hooks.NewRunner(nil, "test-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `printf 'hit\n' >> ` + shellquote.Literal(dispatchLog),
		Timeout: 30,
	})
	return runner, func() int {
		t.Helper()
		data, readErr := os.ReadFile(dispatchLog)
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatalf("read hook dispatch log: %v", readErr)
		}
		return strings.Count(string(data), "hit")
	}
}

// publishCloseBudgetForTest publishes a close budget on s and returns it, so a
// send observes a live cascade exactly as it would during Close.
func publishCloseBudgetForTest(t *testing.T, s *Session, budget time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	t.Cleanup(cancel)
	s.shutdown.budgetMu.Lock()
	s.shutdown.ctx = ctx
	s.shutdown.budgetMu.Unlock()
	t.Cleanup(func() {
		s.shutdown.budgetMu.Lock()
		s.shutdown.ctx = nil
		s.shutdown.budgetMu.Unlock()
	})
	return ctx
}

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/execsupport/shellquote"
)

// A best-effort stream drops a send on a full buffer, so the test can observe
// the chosen publication route without waiting for a consumer.
func newPublicationRouteSession(t *testing.T) *Session {
	t.Helper()
	s := &Session{id: "sess_route", stream: newEventStream(8)}
	t.Cleanup(s.stream.close)
	return s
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

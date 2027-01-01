//go:build linux || darwin

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
)

// The four model-isolation walls (not triggerable / not approvable / not
// observable / not replayable), consolidated.

// Wall 1 — NOT TRIGGERABLE: no model-facing tool can raise an escalation; only the
// harness seam does.
func TestEscalationWall_NotTriggerableByAnyTool(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	for _, name := range s.reg.Names() {
		if strings.Contains(strings.ToLower(name), "escalat") {
			t.Fatalf("no model-facing tool may be named for escalation; found %q", name)
		}
	}
}

// Wall 2 — NOT APPROVABLE / NOT OBSERVABLE via a watch: the escalation event is
// absent from the model-facing watch allowlist, so no model-configured watch can
// see (or react to) it.
func TestEscalationWall_NotModelWatchable(t *testing.T) {
	t.Parallel()
	for name, kind := range watch.ModelEventKinds {
		if kind == events.EventSandboxEscalationRequested {
			t.Fatalf("the escalation event must not be model-watchable (found under %q)", name)
		}
	}
}

// Wall 3 — NOT OBSERVABLE in history: after a full approve→re-run turn, the model's
// history contains only the tool round — the escalation id appears nowhere.
func TestEscalationWall_NotObservableInHistory(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("PAYLOAD"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, readFileTurn(t, outside)...)

	var mu sync.Mutex
	var sawID string
	go func() {
		for ev := range sess.Events() {
			if ev.Kind != events.EventSandboxEscalationRequested {
				continue
			}
			d := ev.Data.(events.SandboxEscalationRequestedData)
			mu.Lock()
			sawID = d.EscalationID
			mu.Unlock()
			_ = sess.ResolveSandboxEscalation(d.EscalationID, true)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "read", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	mu.Lock()
	id := sawID
	mu.Unlock()
	if id == "" {
		t.Fatal("expected an escalation to have been raised")
	}
	sess.mu.Lock()
	blob, _ := json.Marshal(sess.history)
	sess.mu.Unlock()
	if strings.Contains(string(blob), id) {
		t.Fatalf("the escalation id %q must never appear in the model-visible history", id)
	}
	// And the escalation event itself is never a persisted turn kind.
	if strings.Contains(string(blob), "SANDBOX_ESCALATION") {
		t.Fatal("no escalation must be recorded as a transcript turn")
	}
}

// Wall 3b — NOT OBSERVABLE via the snapshot: the thread/read PendingEscalations
// snapshot is a HUMAN-CLIENT field. While an escalation is pending it appears in the
// human snapshot (PendingEscalations) but NEVER in the model's history — the
// snapshot is a separate channel, not built from (or leaking into) what the model sees.
func TestEscalationWall_SnapshotIsHumanOnlyNotInHistory(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/secret/path/xyz")
	done := make(chan tool.ExecResult, 1)
	go func() {
		done <- s.escalateOnSandboxDenial(context.Background(), "read_file", res, func(context.Context) tool.ExecResult { return succeededResult() })
	}()
	awaitPending(t, s, 1)

	snap := s.PendingEscalations()
	if len(snap) != 1 || snap[0].DeniedPath != "/secret/path/xyz" {
		t.Fatalf("the human snapshot must carry the pending escalation: %+v", snap)
	}
	s.mu.Lock()
	blob, _ := json.Marshal(s.history)
	s.mu.Unlock()
	if strings.Contains(string(blob), "/secret/path/xyz") || strings.Contains(string(blob), snap[0].EscalationID) {
		t.Fatalf("the escalation must never appear in the model's history despite the snapshot: %s", blob)
	}
	_ = s.ResolveSandboxEscalation(snap[0].EscalationID, false)
	<-done
}

// Wall 4 — NOT REPLAYABLE: an escalation blocked mid-wait resolves to the typed
// denial (an IsError result) when the session closes, exactly like an interrupted
// ask_user; nothing is persisted to replay. (The pending map is in-memory only.)
func TestEscalationWall_NotReplayable_CloseYieldsErrorPlaceholder(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")
	done := make(chan tool.ExecResult, 1)
	go func() {
		done <- s.escalateOnSandboxDenial(context.Background(), "read_file", res, noRerun(t))
	}()
	awaitPending(t, s, 1)
	s.Close() // interrupt mid-wait
	got := <-done
	if !got.IsError {
		t.Fatal("a mid-wait close must yield an IsError result (the orphan-repair placeholder)")
	}
	// Nothing persists: a fresh restart has no pending escalation to replay.
	if len(pendingIDs(s)) != 0 {
		t.Fatal("no escalation may remain pending after close")
	}
}

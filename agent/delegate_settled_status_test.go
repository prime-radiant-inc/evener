package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// A session samples its whole delegate roster on every delegate update. A
// settled delegate's status is projected once per change to that delegate; a
// running one is projected on every sample, because its clocks move.
func TestRosterProjectsASettledDelegateOncePerChange(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 4)
	seedDelegateControllerIdle(t, c, "dlg_settled", "")
	seedDelegateControllerIdle(t, c, "dlg_changed", "")
	seedDelegateControllerRunning(t, c, "dlg_running", "")
	start := time.Unix(1000, 0).UTC()
	sample := func(at time.Time) map[string]DelegateStatusInfo {
		t.Helper()
		rows := make(map[string]DelegateStatusInfo)
		for _, row := range c.sessionSubtreeStatuses(at, c.rootSessionID) {
			rows[row.DelegateID] = row
		}
		if len(rows) != 3 {
			t.Fatalf("roster = %d delegates, want 3", len(rows))
		}
		return rows
	}
	first := sample(start)
	c.mu.Lock()
	kept := c.settledStatuses["dlg_settled"].aggregate
	_, err := c.appendLocked(delegatestore.Event{Kind: delegatestore.EventDelegateAttentionChanged, DelegateID: "dlg_changed", AttentionChanged: &delegatestore.DelegateAttentionChanged{NeedsAttention: true}})
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	second := sample(start.Add(time.Minute))

	if kept == nil || c.settledStatuses["dlg_settled"].aggregate != kept {
		t.Error("the unchanged delegate was projected again")
	}
	if first["dlg_changed"].NeedsAttention || !second["dlg_changed"].NeedsAttention {
		t.Errorf("changed delegate needs attention = %v then %v, want the change", first["dlg_changed"].NeedsAttention, second["dlg_changed"].NeedsAttention)
	}
	if _, cached := c.settledStatuses["dlg_running"]; cached {
		t.Error("a running delegate's status was kept")
	}
	before, after := first["dlg_running"].RunningForMS, second["dlg_running"].RunningForMS
	if before == nil || after == nil || *after-*before != time.Minute.Milliseconds() {
		t.Errorf("running delegate's elapsed time = %v then %v, want a minute more", before, after)
	}
}

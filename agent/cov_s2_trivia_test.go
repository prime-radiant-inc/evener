package agent

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
)

// s2cov_ tests for small pure helpers with defensive branches that the
// higher-level flows rarely exercise directly.

func TestS2Cov_WarningHookMessage(t *testing.T) {
	t.Parallel()
	wd := events.WarningData{Message: "boom"}
	if got := warningHookMessage(wd); got != "boom" {
		t.Fatalf("value = %q, want boom", got)
	}
	if got := warningHookMessage(events.CompactionTurnData{Kind: "SUMMARY"}); got == "" {
		t.Fatalf("default branch returned empty for non-warning data")
	}
}

func TestS2Cov_JobNotifications(t *testing.T) {
	t.Parallel()
	if got := delivery.Notifications[watchSendSettlement](nil); got != nil {
		t.Fatalf("nil input = %v, want nil", got)
	}
	in := []deliverableJobNotification{
		{Notification: delivery.JobNotification{JobID: "j1", Status: "done"}},
		{Notification: delivery.JobNotification{JobID: "j2", Status: "failed"}},
	}
	out := delivery.Notifications[watchSendSettlement](in)
	if len(out) != 2 || out[0].JobID != "j1" || out[1].JobID != "j2" {
		t.Fatalf("out = %+v, want the two unwrapped notifications", out)
	}
}

package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/llm"
)

func TestRestartEndsWatchesRuntimeLostBeforeReconcileCanSeeThem(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	installed, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from durable registry after restart", installed.WatchID)
	}
	if watch.Active || watch.EndReason != "runtime_lost" {
		t.Errorf("watch after restart = %+v, want inactive runtime_lost", watch)
	}
}

func TestRestartSendsSystemNotificationForNoSendWatch(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	var notified []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) { notified = append(notified, n) })
	if notices := watchChannelNotices(notified); len(notices) != 1 || notices[0].Reason != callbackWatchesCancelledAtRestartMessage {
		t.Errorf("watch-channel notices after restart = %+v, want one callback-cancellation system notification", notices)
	}
	if pending := loadWatchSendRecord(t, restarted).Pending; len(pending) != 0 {
		t.Errorf("pending watch sends = %+v, want none for a no-send watch", pending)
	}
	if len(notified) != 2 || notified[0].JobID != rec.JobID {
		t.Fatalf("owner queue = %+v, want the target's job-stopped notification and cancellation notice", notified)
	}
}

// No-send watch delivery remains live-only by design. The durable registry names
// the receiver so restore can cancel the lost callback and route one explicit
// system notification to that agent; it does not reconstruct individual fires.
func TestNoSendReceiverWatchFiresWithoutLeavingDurableEvidence(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	var received []delivery.JobNotification
	installed, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(n delivery.JobNotification) { received = append(received, n) },
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	feedJob(jm, rec.JobID, []byte("server ready\n"))

	// It matched, and only the live callback knows.
	if len(watchChannelNotices(received)) != 1 {
		t.Fatalf("receiver notifications = %+v, want the one output_match fire", received)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from the durable registry", installed.WatchID)
	}
	// The registry names the receiver, so a restart can ask "whose watch was
	// this".
	if watch.ReceiverSessionID != "S-parent" {
		t.Errorf("registry receiver = %q, want S-parent", watch.ReceiverSessionID)
	}
	// No durable trace of the fire exists. The registry rows are the only events
	// this watch ever wrote.
	registryRows := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID != installed.WatchID {
			continue
		}
		switch event.Kind {
		case jobstore.EventWatchRegistered, jobstore.EventWatchCleared:
			registryRows++
		default:
			t.Errorf("unexpected durable event %q for a no-send watch — callback cancellation does not reconstruct individual fires", event.Kind)
		}
	}
	// Guards the guard: a scan that matched nothing would pass the loop above
	// while proving nothing at all.
	if registryRows == 0 {
		t.Fatalf("scanned no events for watch %q; the evidence check above is vacuous", installed.WatchID)
	}
}

func TestRestartCancelsNoSendReceiverWatchWithSystemNotification(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	installed, err := original.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}
	crashJobManager(t, original)

	var received []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		received = append(received, n)
	})

	notices := watchChannelNotices(received)
	if len(notices) != 1 {
		t.Fatalf("restart cancellation notices = %+v, want exactly one", received)
	}
	reason := strings.TrimSpace(notices[0].Reason)
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(reason, llm.SystemNotificationOpenTag), llm.SystemNotificationCloseTag))
	if !llm.IsMachineryNotificationText(reason) || body == "" {
		t.Fatalf("restart cancellation notice = %q, want a system notification with a nonempty body", notices[0].Reason)
	}
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	if watch := watches[installed.WatchID]; watch == nil || watch.Active || watch.EndReason != "runtime_lost" || watch.ReceiverSessionID != "S-parent" {
		t.Fatalf("watch after restart = %+v, want inactive runtime_lost receiver S-parent", watch)
	}
}

package jobmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	DefaultCloseGrace = 200 * time.Millisecond
}

func newTestJM(t *testing.T) *Manager {
	t.Helper()
	jm, err := NewNoSync(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	return jm
}

func freezeClock(jm *Manager) time.Time {
	jm.now = agenttest.ClockStart
	return jm.Now()
}

func freezeClockAt(jm *Manager, at time.Time) {
	jm.now = func() time.Time { return at }
}

func failAppendN(jm *Manager, kind jobstore.EventKind, n int) *atomic.Int32 {
	var attempts atomic.Int32
	orig := jm.appendEvent
	err := fmt.Errorf("injected %s append failure", kind)
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == kind && int(attempts.Add(1)) <= n {
			return err
		}
		return orig(e)
	}
	return &attempts
}

type createShellOpts struct {
	Command     string
	Intent      string
	Description string
}

func createTestShell(jm *Manager, opts createShellOpts) (*jobstore.JobRecord, error) {
	release, err := jm.beginRetirementMutation("job")
	if err != nil {
		return nil, err
	}
	defer release()
	startedAt := jm.Now()
	jobID, outputPath, output, err := job.CreateOutput(jm.Store(), jm.Dir(), jm.SessionID(), job.MaxOutputRetentionBytes, jm.newJobID, jm.createOutput)
	if err != nil {
		return nil, err
	}
	parentJobID, parentDelegateID, _ := jm.currentJobParent()
	jobProvenance := jm.currentCausalProvenance()
	rec := &jobstore.JobRecord{
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		Command:          opts.Command,
		Intent:           opts.Intent,
		Description:      opts.Description,
		OwnerSessionID:   jm.SessionID(),
		VisibleToSession: jm.SessionID(),
		ParentJobID:      parentJobID,
		ParentDelegateID: parentDelegateID,
		StartedAt:        startedAt,
		Phase:            jobview.PhaseProcessRunning,
		LastActivity:     &startedAt,
		OutputPath:       outputPath,
		Provenance:       provenance.Clone(jobProvenance),
	}
	run := job.NewRun(rec, output, func() {})
	run.DurableStarted = true

	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, ErrClosing
	}
	started := job.StartedEvent(rec)
	if err := jm.appendEvent(started); err != nil {
		jm.mu.Unlock()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, err
	}
	if err := jm.forwardLocked(started); err != nil {
		_ = output.Close()
		if terminalErr := job.AppendStartForwardFailure(rec, output, jm.now, jm.appendEvent); terminalErr != nil {
			run.ForwardDisabled = true
			jm.runs.Put(run)
			jm.mu.Unlock()
			go jm.ShellFinalization(jobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.Clock())
			return nil, fmt.Errorf("%w: %w", err, terminalErr)
		}
		jm.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", errDelayedShellStartForwardFailed, err)
	}
	jm.runs.Put(run)
	jm.mu.Unlock()
	jm.emitJobStarted(started, run)
	return rec, nil
}

func runningJobByID(t *testing.T, jm *Manager, jobID string) *job.Run {
	t.Helper()
	run, _, err := jm.RecordForRead(jobID)
	if err != nil || run == nil {
		t.Fatalf("job %q is not running", jobID)
	}
	return run
}

func loadStoredJobs(jm *Manager) (map[string]*jobstore.JobRecord, error) {
	return jm.Store().Load()
}

func loadJobStoreEvents(t *testing.T, jm *Manager) []jobstore.Event {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(jm.Dir(), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	var evs []jobstore.Event
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e jobstore.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse event %q: %v", line, err)
		}
		evs = append(evs, e)
	}
	return evs
}

func finishRunningTestJob(t *testing.T, jm *Manager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.Finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize job %q: %v", jobID, err)
	}
}

func shellTerminalForTest(jm *Manager, run *job.Run, exitCode int, timedOut bool, waitErr error) (jobstore.Status, string, *int) {
	return jm.ShellTerminalWithSignal(run, exitCode, "", timedOut, waitErr)
}

func onHubObservation(jm *Manager, watchID string, update appwire.SessionWatchUpdate) error {
	return jm.OnHubObservationLookup(watchID, update, false, nil)
}

func newWatchManagerWithCorruptJournal(t *testing.T) *Manager {
	t.Helper()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	output := run.Output
	t.Cleanup(func() {
		if err := jm.Store().Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	s1cov_corruptJobLog(t, filepath.Join(jm.Dir(), "jobs.jsonl"))
	return jm
}

func w2watch_seedDetachedPending(t *testing.T, jm *Manager, watchID, target, sendTo string) *watchConfig {
	t.Helper()
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.SessionID(),
		WatchTarget:             target,
		ResolvedWatchedIdentity: target,
		ResolvedSendTo:          sendTo,
		WatchGeneration:         jobstore.NewWatchGeneration(),
	}
	detached := &watchConfig{
		watchID:    watchID,
		target:     target,
		send:       &watch.Send{To: sendTo},
		generation: pendingKey.WatchGeneration,
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			pendingKey: {
				Key:           pendingKey,
				DeliveryID:    "watch_delivery_" + watchID,
				UpdateSeq:     1,
				Frame:         "observe",
				TriggerReason: "output_match: ready",
			},
		},
		pendingOrder: []jobstore.WatchSendKey{pendingKey},
	}
	jm.mu.Lock()
	jm.watches.MarkDetached(detached)
	jm.mu.Unlock()
	return detached
}

func w2watch_failAppendEventsOnKind(jm *Manager, kind jobstore.EventKind, err error) {
	prev := jm.appendEvents
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, e := range events {
			if e.Kind == kind {
				return err
			}
		}
		return prev(events)
	}
}

func crashJobManager(t *testing.T, jm *Manager) {
	t.Helper()
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatalf("close crashed job store: %v", err)
	}
}

func restartJobManager(t *testing.T, stateDir, sessionID string, enqueue func(delivery.JobNotification)) *Manager {
	t.Helper()
	jm, err := NewNoSync(stateDir, sessionID, enqueue)
	if err != nil {
		t.Fatalf("restart job manager: %v", err)
	}
	jm.notifySystem = func(_ string, message string) bool {
		if enqueue != nil {
			enqueue(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch, Reason: message})
		}
		return true
	}
	freezeClock(jm)
	t.Cleanup(func() { _ = jm.Close() })
	if err := jm.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}
	if err := jm.NoticeUnrestoredWatchEnds(); err != nil {
		t.Fatalf("notice unrestored watch ends: %v", err)
	}
	return jm
}

func requireNoOutputArtifacts(t *testing.T, path string) {
	t.Helper()
	metaPath := path + ".meta.json"
	for _, artifact := range []string{
		path,
		metaPath,
		filepath.Join(filepath.Dir(path), "dropped.txt"),
	} {
		if _, err := os.Stat(artifact); !os.IsNotExist(err) {
			t.Fatalf("expected artifact %q removed, got err=%v", artifact, err)
		}
	}
}

type feedKey struct {
	jm    *Manager
	jobID string
}

var (
	feedOffsetsMu sync.Mutex
	feedOffsets   = map[feedKey]int64{}
)

func (f *finalizeFixture) status(t *testing.T) jobstore.Status {
	t.Helper()
	rec, err := f.jm.LoadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Status
}

func newTimerTestJM(t *testing.T) (*Manager, *agenttest.FakeClock, chan delivery.JobNotification) {
	t.Helper()
	got := make(chan delivery.JobNotification, 64)
	jm, err := NewNoSync(t.TempDir(), jobtest.OwnerSessionID, func(n delivery.JobNotification) { got <- n })
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	jm.clock = clk
	t.Cleanup(func() { jm.Close() })
	return jm, clk, got
}

func recvNotification(t *testing.T, got chan delivery.JobNotification) delivery.JobNotification {
	t.Helper()
	select {
	case n := <-got:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("no notification delivered")
		return delivery.JobNotification{}
	}
}

func noSendCommunicateWatch(t *testing.T, jm *Manager) (*watchConfig, *[]delivery.JobNotification) {
	t.Helper()
	queued := &[]delivery.JobNotification{}
	jm.enqueue = func(n delivery.JobNotification) { *queued = append(*queued, n) }
	installWatchBelowValidation(t, jm, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		return cfg, queued
	}
	t.Fatal("watch not installed")
	return nil, nil
}

func communicateWith(jm *Manager, p *provenance.Causal) {
	jm.OnSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.SessionID(), Data: events.CommunicateData{Message: "reply"}, Provenance: p})
}

func watchDeliveries(jm *Manager, cfg *watchConfig) int {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return cfg.accounting.Deliveries()
}

func watchSendStateLess(a, b *jobstore.WatchSendState) bool {
	return watch.CompareState(a, b) < 0
}

func watchSendKeyLess(a, b jobstore.WatchSendKey) bool {
	return watch.CompareKey(a, b) < 0
}

func (jm *Manager) recordWatchSendPending(state jobstore.WatchSendState, d watchSendDelivery) watchSendPendingRecord {
	record := jm.planWatchSendPending(state, d)
	jm.commitWatchSendPendingRecord(record, d.allowAfterTerminalExpiry)
	return record
}

func installCallerSendWatchWithPending(t *testing.T, jm *Manager) *watchConfig {
	t.Helper()
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	onSessionEventKD(jm, events.EventCommunicate, nil)
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil {
		t.Fatal("installCallerSendWatchWithPending: watch config not found")
	}
	if len(cfg.pendingOrder) == 0 {
		t.Fatal("installCallerSendWatchWithPending: no pending send after busy delivery")
	}
	return cfg
}

const testRosterSegmentRunes = 57344

const watchDeliveryTimeCap = 32

// onSessionEventKD drives the jobManager's session-event entry point with a kind
// and data, wrapping them in a SessionEvent envelope the way Session.emit does.
// Tests that need to set provenance on the event build a full events.SessionEvent
// literal and call jm.onSessionEvent directly instead.
func onSessionEventKD(jm *Manager, kind events.EventKind, data events.EventData) {
	jm.OnSessionEvent(events.SessionEvent{Kind: kind, SessionID: jm.SessionID(), Data: data})
}

// feedJob drives feedJobOutputWithProvenance with the running lifetime offset for a job,
// mirroring the production contract where each chunk's end offset is the job's
// cumulative output byte count. Tests that feed the matcher directly (without an
// OutputStore append) use this so the matcher's monotone-offset invariant holds
// across sequential feeds to the same job.
func feedJob(jm *Manager, jobID string, chunk []byte) {
	feedOffsetsMu.Lock()
	key := feedKey{jm: jm, jobID: jobID}
	feedOffsets[key] += int64(len(chunk))
	end := feedOffsets[key]
	feedOffsetsMu.Unlock()
	jm.FeedJobOutputWithProvenance(jobID, chunk, end, nil)
}

func s1cov_writeJobLog(t *testing.T, stateDir, sessID string, events ...jobstore.Event) string {
	t.Helper()
	dir := JobsDir(stateDir, sessID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("open jobstore: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatalf("append %s: %v", event.Kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close jobstore: %v", err)
	}
	return path
}

func s1cov_corruptJobLog(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open for corrupt: %v", err)
	}
	if _, err := f.WriteString("{not valid json\n"); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// journalJobRecord appends a start, and when terminalGen is set a finish with
// the given status and reason, for a job with the given owner and parent.
func journalJobRecord(t *testing.T, jm *Manager, jobID, owner, parent string, status jobstore.Status, reason, terminalGen string) {
	t.Helper()
	at := agenttest.ClockStart()
	events := []jobstore.Event{{Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: owner, VisibleToSession: jm.SessionID(), ParentJobID: parent, StartedAt: &at}}
	if status.IsTerminal() {
		events = append(events, jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: jobID, Status: status, Reason: reason, EndedAt: &at, TerminalGen: terminalGen})
	}
	if err := jm.appendJobEvents(events); err != nil {
		t.Fatal(err)
	}
}

// journalJob appends a start record for jobID to jm's store, owned by owner and
// parented to parentJobID.
func journalJob(t *testing.T, jm *Manager, jobID, ownerSessionID, parentJobID string, at time.Time) {
	t.Helper()
	if err := jm.Store().Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: ownerSessionID, VisibleToSession: jm.SessionID(), ParentJobID: parentJobID, StartedAt: &at,
	}); err != nil {
		t.Fatal(err)
	}
}

func closeJobJournal(t *testing.T, store *jobstore.Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("close job journal: %v", err)
	}
}

// awaitSignal waits for ch to close. Scripted steps call it on provider
// goroutines, so a hang is reported with Errorf, never Fatalf; waitForTestSignal
// is the Fatalf form for the test goroutine.
func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(testwait.BudgetOrCeiling(t)):
		t.Errorf("timed out waiting for %s", what)
	}
}

// awaitWithin fails loudly if fn has not returned within the budget. A wedged
// producer and a slow machine are indistinguishable to a bare receive, and only
// one of them should be allowed to consume the package timeout.
func awaitWithin(t *testing.T, budget time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(budget):
		t.Fatalf("%s did not finish within %s", what, budget)
	}
}

func exactWatchSendEvent(event jobstore.Event, kind jobstore.EventKind, state jobstore.WatchSendState) bool {
	return event.Kind == kind && event.WatchSend != nil && event.WatchSend.DeliveryID == state.DeliveryID && event.WatchSend.UpdateSeq == state.UpdateSeq
}

func countExactWatchSendEvents(events []jobstore.Event, kind jobstore.EventKind, state jobstore.WatchSendState) int {
	count := 0
	for _, event := range events {
		if exactWatchSendEvent(event, kind, state) {
			count++
		}
	}
	return count
}

// countWatchSends counts journaled watch-send events for watchID whose trigger
// identity equals want.
func countWatchSends(t *testing.T, jm *Manager, watchID, want string) int {
	t.Helper()
	count := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watchID && event.WatchSend.TriggerIdentity == want {
			count++
		}
	}
	return count
}

func configureHubWatch(jm *Manager, ref, instance, generation, caller string, selectors []string, completion bool) (watch.Result, error) {
	return jm.ConfigureHubWatchContext(context.Background(), ref, instance, generation, caller, selectors, completion, "", 0)
}

func rosterTestEvents(t *testing.T, jm *Manager, id string) []jobstore.WatchSendState {
	t.Helper()
	var got []jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == id {
			got = append(got, *event.WatchSend)
		}
	}
	return got
}

func rosterUpdate(revision uint64, initial bool, entries ...appwire.RosterEvent) appwire.SessionWatchUpdate {
	return appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: revision, Initial: initial, Events: entries}}
}

func rosterEntry(ref, kind string) appwire.RosterEvent {
	return appwire.RosterEvent{Ref: ref, Level: "needs_you", Kind: kind}
}

func rosterFrameField(frame, field string) string {
	_, value, _ := strings.Cut("\n"+frame, "\n"+field)
	line, _, _ := strings.Cut(value, "\n")
	return line
}

func rosterFrameEntries(t *testing.T, frame string) []appwire.RosterEvent {
	t.Helper()
	payload := rosterFrameField(frame, "roster_events: ")
	if payload == "" {
		t.Fatalf("missing structured roster events: %s", frame)
	}
	var entries []appwire.RosterEvent
	if err := json.Unmarshal([]byte(payload), &entries); err != nil {
		t.Fatal(err)
	}
	return entries
}

func rosterJSONFieldForTest[T any](t *testing.T, fields map[string]json.RawMessage, key string) T {
	t.Helper()
	var value T
	if raw, ok := fields[key]; ok {
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("roster field %s: %v", key, err)
		}
	}
	return value
}

func rosterSegmentForTest(frame string) string {
	var out strings.Builder
	for line := range strings.SplitSeq(frame, "\n") {
		if strings.HasPrefix(line, "roster_") || strings.HasPrefix(line, "recovery: ") {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func equalRosterEvent(a, b appwire.RosterEvent) bool {
	return a.Kind == b.Kind && appwire.EqualAttentionEntry(a.AttentionEntry, b.AttentionEntry)
}

func managerWatchActive(jm *Manager, id string) bool {
	observed, _ := jm.ObserveWatchByID(id)
	return observed != nil
}

// Terminal delivery retries need an advancing clock.
func newHubWatchManager(t *testing.T) *Manager {
	t.Helper()
	jm, err := NewNoSync(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jm.Close() })
	return jm
}

// hubWorkerObserve feeds one communicate observation of local:worker to the
// watch, or — with terminal — an accepted terminal-done entry that satisfies a
// completion watch.
func hubWorkerObserve(jm *Manager, watchID, entry string, terminal bool) error {
	metadata := appwire.SessionObservationMetadata{
		Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker",
		EntryID: entry, CausalKnown: true,
	}
	if terminal {
		accepted := true
		metadata.EndTurn, metadata.EndReason, metadata.TerminalAccepted = true, "done", &accepted
	}
	return onHubObservation(jm, watchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata})
}

func hubWatchPendingSends(t *testing.T, jm *Manager, watchID string) []jobstore.WatchSendState {
	t.Helper()
	var sends []jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watchID {
			sends = append(sends, *event.WatchSend)
		}
	}
	return sends
}

func hubWatchSentIdentities(sends []jobstore.WatchSendState) []string {
	identities := make([]string, 0, len(sends))
	for _, send := range sends {
		identities = append(identities, send.TriggerIdentity)
	}
	return identities
}

func watchAccounting(deliveries int, stamps ...time.Time) watch.Accounting {
	var a watch.Accounting
	for range deliveries {
		a.CountDelivery()
	}
	for _, stamp := range stamps {
		a.StampDelivery(stamp)
	}
	return a
}

func fullWatchTimeline() watch.Accounting {
	var a watch.Accounting
	for i := range watchDeliveryTimeCap {
		a.CountDelivery()
		a.StampDelivery(agenttest.ClockStart().Add(time.Duration(i) * time.Second))
	}
	return a
}

func checkFrozenWatchTimeline(t *testing.T, jm *Manager, snapshot *watch.Snapshot) {
	t.Helper()
	jm.mu.Lock()
	live := jm.watches.Get(watchKey{Target: "job_one"})
	jm.countWatchDeliveryLocked(live)
	jm.mu.Unlock()
	liveSnapshot, _ := jm.ObserveWatchByID(snapshot.ID)
	if liveSnapshot == nil {
		t.Fatalf("live watch %s is no longer installed after delivery", snapshot.ID)
	}
	count := liveSnapshot.Accounting.Deliveries()
	if count != watchDeliveryTimeCap+1 || snapshot.Accounting.Deliveries() != watchDeliveryTimeCap {
		t.Fatalf("after delivery: live count = %d, snapshot count = %d", count, snapshot.Accounting.Deliveries())
	}
	times := snapshot.Accounting.DeliveryTimes()
	if len(times) != watchDeliveryTimeCap || times[0] != agenttest.ClockStart().Format(time.RFC3339Nano) {
		t.Fatalf("snapshot timeline after live overwrite = %v", times)
	}
}

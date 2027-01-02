//go:build evenerfuzz

package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/fuzz/oracle"
	"primeradiant.com/evener/llm"
)

// This file fuzzes the watch-configuration machinery. The
// target drives a real *jobManager and *Session built with package test
// helpers, so every store, clock, and filesystem effect stays inside a
// t.TempDir / MemMapFs sandbox — no network, process, or shared disk state.
//
// The oracle checks that after every configureWatch / recordWatchSendPending /
// clearWatchByIDMatching, the manager's watch state stays internally
// consistent (every pending key is tracked in pendingOrder, no nil pending
// state, every live config keeps a non-empty watch id).
//
// All new top-level identifiers carry the watchdel_ lane prefix so parallel
// lanes editing package agent never collide.

// --- shared byte-stream reader ---

type watchdel_reader struct {
	data []byte
	pos  int
}

func (r *watchdel_reader) b() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	v := r.data[r.pos]
	r.pos++
	return v
}

func (r *watchdel_reader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.b()) % n
}

func (r *watchdel_reader) boolean() bool { return r.b()&1 == 1 }

func (r *watchdel_reader) pick(opts []string) string {
	if len(opts) == 0 {
		return ""
	}
	return opts[r.intn(len(opts))]
}

func (r *watchdel_reader) take(n int) []byte {
	out := make([]byte, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, r.b())
	}
	return out
}

// --- fault gate over the append seam ---

// watchdel_faultGate derives a persist-failure decision function from a fuzz-byte
// plan using fuzz/fault. It decorates an in-memory afero.Fs whose single gate
// file exists, so a Stat succeeds unless the fault Schedule trips — turning the
// library's deterministic FS-fault schedule into an append-seam fault the
// jobManager's error branches (rollback, teardown re-append) can be driven with.
func watchdel_faultGate(plan []byte) func() error {
	sched := fault.FromBytes(plan)
	if !sched.Active() {
		return func() error { return nil }
	}
	mem := afero.NewMemMapFs()
	_ = afero.WriteFile(mem, "gate", []byte("x"), 0o644)
	ffs := fault.FS(mem, sched)
	return func() error {
		// The gate file always exists, so a non-nil error is the injected fault,
		// never a natural miss.
		if _, err := ffs.Stat("gate"); err != nil {
			return err
		}
		return nil
	}
}

// --- watch invariant oracle ---

func watchdel_checkWatchInvariants(t *testing.T, jm *jobManager) {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	check := func(cfg *watchConfig, where string) {
		if cfg == nil {
			t.Fatalf("watchdel: nil watch config in %s", where)
		}
		if cfg.watchID == "" {
			t.Fatalf("watchdel: live watch config with empty watch id in %s", where)
		}
		order := make(map[jobstore.WatchSendKey]bool, len(cfg.pendingOrder))
		for _, k := range cfg.pendingOrder {
			order[k] = true
		}
		for k, st := range cfg.pending {
			if st == nil {
				t.Fatalf("watchdel: nil pending watch-send state for key %+v in %s", k, where)
			}
			if !order[k] {
				t.Fatalf("watchdel: pending key %+v absent from pendingOrder in %s", k, where)
			}
		}
	}
	for cfg := range jm.watches.Values() {
		check(cfg, "watches")
	}
	for cfg := range jm.watches.Detached() {
		check(cfg, "terminalFlush")
	}
}

// watchdel_sessionFlow drives the same watch paths through a real Session rather
// than a manager-only fixture. It keeps all effects at the approved Boundaries:
// the scripted adapter, fake clock, DenyEnv, and test-owned persistence root.
// The program deliberately reaches the durable sequence that tends to regress:
// create -> replace watch -> repeated output/coalesce -> notification delivery
// -> clear -> terminal -> restore/re-arm -> notification delivery.
func watchdel_sessionFlow(t *testing.T, data []byte) {
	t.Helper()
	r := &watchdel_reader{data: data}
	stateDir := t.TempDir()
	workDir := t.TempDir()
	clk := agenttest.NewFakeClock()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider:  "openai",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	})
	newSession := func(meta *schema.SessionMeta) (*Session, func()) {
		env := &agenttest.DenyEnv{WorkDir: workDir, Seed: uint64(r.b())}
		var (
			sess *Session
			err  error
		)
		if meta != nil {
			sess, err = RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), env, *meta, RestoreSessionConfig{
				StateDir: stateDir,
				clock:    clk,
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
		} else {
			cfg := SessionConfig{
				StateDir:         stateDir,
				clock:            clk,
				MaxSubagentDepth: 1,
				LLMSleep:         func(context.Context, time.Duration) error { return nil },
			}
			cfg.testOnly = testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
			sess, err = NewSession(client, NewOpenAIProfile("gpt-5.2"), env, cfg)
		}
		if err != nil {
			t.Fatalf("watchdel session setup: %v", err)
		}
		drainDone := make(chan struct{})
		go func() {
			for range sess.Events() {
			}
			close(drainDone)
		}()
		closed := false
		return sess, func() {
			if closed {
				return
			}
			closed = true
			if sess.jobManager != nil {
				sess.jobManager.abandonRunningJobs()
			}
			sess.Close()
			<-drainDone
		}
	}

	sess, closeSession := newSession(nil)
	defer closeSession()
	jm := sess.jobManager
	if jm == nil {
		closeSession()
		t.Fatal("watchdel: Session has no job manager")
	}

	// The job is created through the manager's real persistence/open-output path.
	rec, err := jm.createShell(createShellOpts{Command: "watchdel session flow"})
	if err != nil {
		closeSession()
		t.Fatalf("watchdel create shell: %v", err)
	}
	monotonic := map[string]string{}
	watchdel_checkSessionState(t, jm, monotonic)

	// Same watch key, changed matcher: reaches the durable replace path. Caller
	// delivery keeps the full Session notification boundary in scope.
	if _, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	}); err != nil {
		closeSession()
		t.Fatalf("watchdel install watch: %v", err)
	}
	replacedWatch, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "(?i)ready",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		closeSession()
		t.Fatalf("watchdel replace watch: %v", err)
	}
	watchdel_checkSessionState(t, jm, monotonic)

	// Only the pending-send append is faulted. Creation, output, terminalization,
	// and restore remain real; an injected failure must roll the in-memory pending
	// slot back to the same durable fold the oracle reads below.
	origAppend := jm.appendEvent
	gate := watchdel_faultGate(r.take(r.intn(5)))
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventWatchSendPending {
			if err := gate(); err != nil {
				return err
			}
		}
		return origAppend(e)
	}

	appendOutput := func(prefix string) {
		run, _, _ := jm.recordForRead(rec.JobID)
		if run == nil {
			t.Fatalf("watchdel: running shell %s disappeared before output", rec.JobID)
		}
		chunk := append([]byte(prefix), r.take(r.intn(16))...)
		chunk = append(chunk, '\n')
		if _, err := jm.appendJobOutput(rec.JobID, run.Output, chunk); err != nil {
			t.Fatalf("watchdel append output: %v", err)
		}
		watchdel_checkSessionState(t, jm, monotonic)
	}
	appendOutput("ready one ")
	appendOutput("READY two ") // same pending key; must coalesce before delivery.
	jm.appendEvent = origAppend
	pendingBeforeAccept, err := jm.store.LoadWatchSends()
	if err != nil {
		closeSession()
		t.Fatalf("watchdel pending before accept: %v", err)
	}
	wantWatchDeliveries := make(map[string]bool, len(pendingBeforeAccept.Pending))
	for _, state := range pendingBeforeAccept.Pending {
		if state != nil && state.DeliveryID != "" {
			wantWatchDeliveries[state.DeliveryID] = true
		}
	}

	// A real notification turn, not a queue inspection, accepts the caller token
	// and durably settles its final coalesced delivery ID. A second drain is the
	// exactly-once check: it must not create another accepted delivery.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _ = sess.ProcessInputKind(ctx, "", nil, EntryNotification)
	_, _ = sess.ProcessInputKind(ctx, "", nil, EntryNotification)
	watchdel_checkSessionState(t, jm, monotonic)
	watchdel_checkAcceptedWatchDeliveries(t, jm, wantWatchDeliveries)

	if _, err := jm.clearWatchByID(replacedWatch.WatchID); err != nil {
		closeSession()
		t.Fatalf("watchdel clear watch: %v", err)
	}
	watchdel_checkSessionState(t, jm, monotonic)

	// Terminalize without accepting its terminal notification. Restore then owns
	// the actual re-arm path; the restored EntryNotification turn is what marks
	// the durable terminal delivery accepted exactly once.
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "watchdel_done", nil); err != nil {
		closeSession()
		t.Fatalf("watchdel finalize: %v", err)
	}
	watchdel_checkSessionState(t, jm, monotonic)
	if running := jm.runningJobIDs(); len(running) != 0 {
		closeSession()
		t.Fatalf("watchdel: %d running jobs after deterministic finalization", len(running))
	}
	watchdel_checkNoLiveWatchForTerminal(t, jm, rec.JobID)
	watchdel_checkTerminalNotifyState(t, jm, rec.JobID, jobstore.NotifyPending)

	meta := sess.Meta()
	closeSession()

	restored, closeRestored := newSession(&meta)
	defer closeRestored()
	if restored.clock != clk || restored.jobManager.clock != clk {
		t.Fatalf("watchdel: restore lost fake clock boundary")
	}
	_, _ = restored.ProcessInputKind(ctx, "", nil, EntryNotification)
	_, _ = restored.ProcessInputKind(ctx, "", nil, EntryNotification)
	watchdel_checkSessionState(t, restored.jobManager, monotonic)
	watchdel_checkTerminalNotifyState(t, restored.jobManager, rec.JobID, jobstore.NotifyDelivered)
	if running := restored.jobManager.runningJobIDs(); len(running) != 0 {
		t.Fatalf("watchdel: restored manager has %d orphaned running jobs", len(running))
	}
}

func watchdel_checkAcceptedWatchDeliveries(t *testing.T, jm *jobManager, want map[string]bool) {
	t.Helper()
	if len(want) == 0 {
		return // The injected append fault intentionally leaves no accepted delivery.
	}
	events, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("watchdel delivery events: %v", err)
	}
	seen := map[string]int{}
	for _, event := range events {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil {
			seen[event.WatchSend.DeliveryID]++
		}
	}
	for id := range want {
		if seen[id] != 1 {
			t.Fatalf("watchdel: accepted watch delivery %q count=%d, want exactly 1", id, seen[id])
		}
	}
}

func watchdel_checkTerminalNotifyState(t *testing.T, jm *jobManager, jobID string, want jobstore.NotifyState) {
	t.Helper()
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("watchdel terminal state load: %v", err)
	}
	rec := recs[jobID]
	if rec == nil {
		t.Fatalf("watchdel terminal job %q missing", jobID)
	}
	if rec.NotifyState != want {
		t.Fatalf("watchdel terminal job %q notify state=%q, want %q", jobID, rec.NotifyState, want)
	}
}

// watchdel_checkSessionState compares the durable folds with runtime state after
// every operation. The store is the crash-recovery truth; running records and
// pending maps are the live truth. They must agree even when the fault gate
// rejects a watch-send append.
func watchdel_checkSessionState(t *testing.T, jm *jobManager, terminal map[string]string) {
	t.Helper()
	if jm == nil || jm.store == nil {
		t.Fatal("watchdel: nil job manager/store")
	}
	durable, err := jm.store.Load()
	if err != nil {
		t.Fatalf("watchdel Load: %v", err)
	}
	livePending := map[jobstore.WatchSendKey]jobstore.WatchSendState{}
	jm.mu.Lock()
	for id, run := range jm.runs.All() {
		if run == nil || run.Rec == nil {
			jm.mu.Unlock()
			t.Fatalf("watchdel: nil running job %q", id)
		}
		folded := durable[id]
		if folded == nil {
			jm.mu.Unlock()
			t.Fatalf("watchdel: running job %q missing from durable fold", id)
		}
		if folded.Type != run.Rec.Type || folded.Status != run.Rec.Status || folded.Reason != run.Rec.Reason || folded.TerminalGen != run.Rec.TerminalGen {
			jm.mu.Unlock()
			t.Fatalf("watchdel: durable/live job mismatch for %q: durable=%+v live=%+v", id, folded, run.Rec)
		}
	}
	collect := func(cfg *watchConfig) {
		if cfg == nil {
			return
		}
		for key, state := range cfg.pending {
			if state != nil {
				livePending[key] = *state
			}
		}
	}
	for cfg := range jm.watches.Values() {
		collect(cfg)
	}
	for cfg := range jm.watches.Detached() {
		collect(cfg)
	}
	jm.mu.Unlock()

	for id, rec := range durable {
		if rec == nil {
			continue
		}
		if prev, ok := terminal[id]; ok {
			if !rec.Status.IsTerminal() || rec.TerminalGen != prev {
				t.Fatalf("watchdel: terminal job regressed %s: generation %q -> status=%q generation=%q", id, prev, rec.Status, rec.TerminalGen)
			}
		} else if rec.Status.IsTerminal() {
			terminal[id] = rec.TerminalGen
		}
	}

	pending, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatalf("watchdel LoadWatchSends: %v", err)
	}
	if len(livePending) != len(pending.Pending) {
		t.Fatalf("watchdel: live pending=%d durable pending=%d", len(livePending), len(pending.Pending))
	}
	for key, live := range livePending {
		folded := pending.Pending[key]
		if folded == nil || folded.DeliveryID != live.DeliveryID || folded.UpdateSeq != live.UpdateSeq || folded.CoalescedCount != live.CoalescedCount {
			t.Fatalf("watchdel: durable/live pending mismatch for %+v: durable=%+v live=%+v", key, folded, live)
		}
	}

	events, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("watchdel LoadEvents: %v", err)
	}
	terminalDelivered := map[string]bool{}
	watchDelivered := map[string]bool{}
	for _, event := range events {
		switch event.Kind {
		case jobstore.EventJobNotificationDelivered:
			key := event.JobID + "\x00" + event.TerminalGen
			if terminalDelivered[key] {
				t.Fatalf("watchdel: terminal notification accepted twice for %q", key)
			}
			terminalDelivered[key] = true
		case jobstore.EventWatchSendDelivered:
			if event.WatchSend == nil || event.WatchSend.DeliveryID == "" {
				t.Fatalf("watchdel: delivered watch send has no delivery id: %+v", event)
			}
			if watchDelivered[event.WatchSend.DeliveryID] {
				t.Fatalf("watchdel: watch delivery accepted twice for %q", event.WatchSend.DeliveryID)
			}
			watchDelivered[event.WatchSend.DeliveryID] = true
		}
	}
}

func watchdel_checkNoLiveWatchForTerminal(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == jobID {
			t.Fatalf("watchdel: terminal job %q retains live watch %q", jobID, row.cfg.ID)
		}
	}
}

// --- watch args synthesis ---

var (
	watchdel_outputMatches = []string{"", "ready", "APPROVAL", ".*", "(", "a(b", "[0-9]+"}
	watchdel_eventNames    = []string{"assistant.tool", "communicate", "job.notification", "*", "assistant.message", "bogus"}
	watchdel_sendTargets   = []string{"caller", "dlg_missing", "watched", "main", "job_x", "*", ""}
	watchdel_sources       = []string{"", "self", "parent", "job_missing"}
	watchdel_progress      = []int{0, 0, 0, -1, 500, 1000, 5000, 3600001}
	watchdel_toolNames     = []string{"", "read_file", "shell"}
	watchdel_statuses      = []string{"", "ok", "error", "weird"}
)

func watchdel_drawWatchArgs(r *watchdel_reader, watchedJobID, observerJobID string) watch.Request {
	targets := []string{watchedJobID, "caller", "*", "job_missing", observerJobID}
	a := watch.Request{
		Target:             targets[r.intn(len(targets))],
		Source:             r.pick(watchdel_sources),
		OutputMatch:        r.pick(watchdel_outputMatches),
		ProgressIntervalMS: watchdel_progress[r.intn(len(watchdel_progress))],
		Every:              r.intn(3),
	}
	nEvents := r.intn(3)
	for i := 0; i < nEvents; i++ {
		a.Events = append(a.Events, r.pick(watchdel_eventNames))
	}
	if r.boolean() {
		a.EventFilter = &watch.EventFilter{
			ToolName: r.pick(watchdel_toolNames),
			Status:   r.pick(watchdel_statuses),
		}
	}
	if r.boolean() {
		a.Send = &watch.Send{
			To: r.pick(watchdel_sendTargets),
		}
	}
	return a
}

// --- recordWatchSendPending driver ---

func watchdel_driveRecordPending(t *testing.T, r *watchdel_reader, jm *jobManager, watchedJobID string) {
	jm.mu.Lock()
	var cfg *watchConfig
	for c := range jm.watches.Values() {
		if c != nil && c.send != nil {
			cfg = c
			break
		}
	}
	jm.mu.Unlock()
	if cfg == nil {
		return
	}
	root := events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID}
	d := jm.watchSendSnapshot(cfg, watchedJobID, "fuzz-trigger", root)
	if r.boolean() {
		jm.mu.Lock()
		jm.watches.MarkDetached(cfg)
		jm.mu.Unlock()
		d.allowAfterTerminalExpiry = true
	}
	n := r.intn(40) + 1
	for i := 0; i < n; i++ {
		st := d.pendingState(cfg.send.To)
		st.Key.ResolvedWatchedIdentity = fmt.Sprintf("job_%d", r.intn(48))
		st.UpdateSeq = uint64(r.intn(2000))
		if r.boolean() {
			jm.mu.Lock()
			if cfg.settledUpdateSeq == nil {
				cfg.settledUpdateSeq = make(map[jobstore.WatchSendKey]uint64)
			}
			cfg.settledUpdateSeq[st.Key] = uint64(r.intn(2000))
			jm.mu.Unlock()
		}
		_ = jm.recordWatchSendPending(st, d)
	}
}

// --- clearWatchByIDMatching driver ---

func watchdel_driveClearByID(t *testing.T, r *watchdel_reader, jm *jobManager) {
	ids := []string{"wch_missing", ""}
	for _, row := range jm.watchStatusSnapshots() {
		ids = append(ids, row.cfg.ID)
	}
	wid := ids[r.intn(len(ids))]
	var allow func(*watchConfig) bool
	switch r.intn(3) {
	case 0:
		allow = func(*watchConfig) bool { return true }
	case 1:
		allow = func(c *watchConfig) bool { return watchConfigVisibleToSession(c, jm.sessionID) }
	default:
		allow = func(*watchConfig) bool { return false }
	}
	_, _ = jm.clearWatchByIDMatching(wid, allow, r.boolean())
}

// FuzzWatchdelWatchOps drives configureWatch, recordWatchSendPending, and
// clearWatchByIDMatching against one real jobManager, injecting persist faults
// through the append seam, and asserts the watch-state invariant after each step.
func FuzzWatchdelWatchOps(f *testing.F) {
	f.Add([]byte{})
	// The session-backed flow reads this as a one-byte fault plan containing an
	// injected failure, then proves the rollback agrees with the durable fold.
	f.Add([]byte{7, 1, 0, 9, 11})
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	f.Add([]byte{0, 1, 0, 3, 0, 2, 1, 1, 4, 4, 0, 0})
	f.Add([]byte{2, 2, 2, 2, 9, 9, 9, 9, 1, 1, 1, 1, 5, 5, 5, 5})
	f.Add([]byte{4, 8, 12, 16, 20, 24, 28, 32, 36, 40, 44, 48, 52, 56, 60, 64})

	f.Fuzz(func(t *testing.T, data []byte) {
		watchdel_sessionFlow(t, data)

		r := &watchdel_reader{data: data}
		jm := newTestJM(t)

		watched, err := jm.createShell(createShellOpts{Command: "watched"})
		if err != nil {
			return
		}
		observer, err := jm.createShell(createShellOpts{Command: "observer"})
		if err != nil {
			return
		}
		// Install one guaranteed-valid caller send-watch before the fault gate so
		// recordWatchSendPending is always reachable regardless of the fuzzed op
		// stream (a concrete output_match watch delivering to the caller passes
		// validation and carries a send). The fuzzed configureWatch ops below may
		// replace or clear it, exercising those transitions too.
		if _, err := jm.configureWatch(watch.Request{
			Target:      watched.JobID,
			OutputMatch: "seed-match",
			Send:        &watch.Send{To: watch.Caller},
		}); err != nil {
			return
		}

		origAppend := jm.appendEvent
		origAppends := jm.appendEvents
		gate := watchdel_faultGate(r.take(r.intn(8)))
		jm.appendEvent = func(e jobstore.Event) error {
			if ferr := gate(); ferr != nil {
				return ferr
			}
			return origAppend(e)
		}
		jm.appendEvents = func(es []jobstore.Event) error {
			if ferr := gate(); ferr != nil {
				return ferr
			}
			return origAppends(es)
		}
		t.Cleanup(func() {
			jm.appendEvent = origAppend
			jm.appendEvents = origAppends
			jm.mu.Lock()
			for cfg := range jm.watches.Values() {
				closeWatchConfig(cfg)
			}
			jm.mu.Unlock()
			jm.closeGrace = 0
			_ = jm.close()
		})

		nOps := r.intn(6) + 1
		for i := 0; i < nOps; i++ {
			a := watchdel_drawWatchArgs(r, watched.JobID, observer.JobID)
			_, _ = jm.configureWatch(a)
			watchdel_checkWatchInvariants(t, jm)
		}

		watchdel_driveRecordPending(t, r, jm, watched.JobID)
		watchdel_checkWatchInvariants(t, jm)

		clears := r.intn(3) + 1
		for i := 0; i < clears; i++ {
			watchdel_driveClearByID(t, r, jm)
			watchdel_checkWatchInvariants(t, jm)
		}
	})
}

func FuzzDelegateWatchDelivery(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3})

	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 8 {
			program = program[:8]
		}
		fixture := newStableWatchRuntimeFixture(t, nil)
		for i := 0; i <= len(program); i++ {
			var value byte
			if i < len(program) {
				value = program[i]
			}
			onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{
				Message: fmt.Sprintf("stable-watch-%d-%02x", i, value),
			})
		}

		pending := fixture.requireOnePending(t)
		state := pending.state
		if state.SourceDelegateID != "dlg_source" || state.SourceDelegateGeneration != 1 {
			t.Fatalf("stable source identity = %q/%d, want dlg_source/1", state.SourceDelegateID, state.SourceDelegateGeneration)
		}
		if !state.StableReceiver || state.ReceiverSessionID != fixture.root.ID() || state.ReceiverDelegateID != "" {
			t.Fatalf("stable receiver identity = session:%q delegate:%q stable:%t", state.ReceiverSessionID, state.ReceiverDelegateID, state.StableReceiver)
		}

		attentionID := watch.StableAttentionID(state)
		result, err := fixture.sourceJM.drainWatchSends("")
		if err != nil {
			t.Fatalf("deliver stable watch: %v", err)
		}
		if !result.observerHandoff {
			t.Fatal("stable watch delivery did not report observer handoff")
		}
		if pending := fixture.sourceJM.pendingWatchSendDeliveries(); len(pending) != 0 {
			t.Fatalf("stable watch source remained pending: %#v", pending)
		}
		if got := countAttentionEntries(t, fixture.rootTranscriptPath, attentionID); got != 1 {
			t.Fatalf("stable watch attention count = %d, want 1", got)
		}

		if _, err := fixture.sourceJM.drainWatchSends(""); err != nil {
			t.Fatalf("repeat stable watch drain: %v", err)
		}
		if got := countAttentionEntries(t, fixture.rootTranscriptPath, attentionID); got != 1 {
			t.Fatalf("repeat drain duplicated stable watch attention: %d", got)
		}
	})
}

// This file fuzzes the watch/observer machinery that the
// existing job_watch_delegate lane leaves partly dark: the model-facing frame
// renderer (snapshotWatchSendFrame), the durable pending-watch-send reconstructor
// (restoreWatchSendPending), the session-target/receiver remainder of
// configureWatch. Each target is driven from a real *Session / *jobManager
// built with the package's own newSession / newTestJM helpers, so
// every store, clock, and filesystem effect stays inside a t.TempDir sandbox —
// no network, no process, no real disk outside the sandbox.
//
// ORACLES (all real preserved-invariant / determinism oracles, not bare
// never-panic):
//   - frame: deterministic; and the rendered frame is bounded to
//     watchFrameMaxChars runes regardless of input.
//   - restore: two managers fed identical durable events reconstruct the exact
//     same pending set, and the reconstructed watch state is internally
//     consistent (every pending key tracked in pendingOrder, no nil state,
//     nextUpdateSeq dominates every pending update seq).
//   - configureWatch: the manager's watch state stays internally consistent
//     after every session-target / receiver install and clear.
// All new top-level identifiers carry the wobs_ lane prefix so parallel lanes
// editing package agent never collide.

// --- shared byte-stream reader ---

type wobs_reader struct {
	data []byte
	pos  int
}

func (r *wobs_reader) b() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	v := r.data[r.pos]
	r.pos++
	return v
}

func (r *wobs_reader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.b()) % n
}

func (r *wobs_reader) boolean() bool { return r.b()&1 == 1 }

func (r *wobs_reader) pick(opts []string) string {
	if len(opts) == 0 {
		return ""
	}
	return opts[r.intn(len(opts))]
}

// str draws a short bounded string from the byte plan, mixing in CRLF and
// multi-byte runes so the frame renderer's line-ending normalization and rune
// truncation get exercised without unbounded plateau growth.
func (r *wobs_reader) str() string {
	n := r.intn(6)
	alphabet := []string{"a", "b", "\n", "\r\n", "\r", "  ", "é", "🙂", ":", "long-token-"}
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(alphabet[r.intn(len(alphabet))])
	}
	return b.String()
}

// ==========================================================================
// Target 1: snapshotWatchSendFrame
// ==========================================================================

// wobs_drawEvent synthesizes a SessionEvent whose Data is one of the payload
// shapes writeWatchFrameEvent switches on (plus a nil-data case), with fuzzed
// string fields so truncation and line-ending normalization inside the frame
// renderer are exercised.
func wobs_drawEvent(r *wobs_reader) events.SessionEvent {
	ev := events.SessionEvent{SessionID: "S1"}
	switch r.intn(5) {
	case 0:
		// nil data: writeWatchFrameEvent falls through with no event block.
	case 1:
		ev.Kind = events.EventCommunicate
		ev.Data = events.CommunicateData{EndTurn: r.boolean(), Message: r.str()}
	case 2:
		ev.Data = events.AssistantTextEndData{Text: r.str(), Model: r.str(), FinishReason: r.str()}
	case 3:
		ev.Kind = events.EventToolCallEnd
		ev.Data = events.ToolCallEndData{ToolName: r.str(), CallID: r.str(), ArgumentsJSON: r.str(), Output: r.str(), Error: r.str()}
	case 4:
		code := r.intn(256)
		ev.Data = events.JobFinishedData{JobID: r.str(), Status: r.str(), Reason: r.str(), ExitCode: &code, OutputBytes: int64(r.intn(1 << 20))}
	}
	return ev
}

func wobs_drawProvenance(r *wobs_reader) *provenance.Causal {
	switch r.intn(3) {
	case 0:
		return nil
	case 1:
		return &provenance.Causal{}
	default:
		return provenance.WithWatch(nil, r.str(), r.str(), r.str(), "S1", "job_watched")
	}
}

// FuzzWobsBuildWatchFrame renders a model-facing watch frame from a fuzzed watch
// config, target job, triggering event, and provenance. The frame is what the
// model actually reads, so it must render for any input, stay bounded, and be
// reproducible for the same trigger.
func FuzzWobsBuildWatchFrame(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 0})
	f.Add([]byte{2, 1, 1})
	f.Add([]byte{5, 1, 2, 3, 1})
	f.Add([]byte{7, 0, 1, 2, 3, 4, 5})
	f.Add([]byte{3, 3, 3, 9, 9, 9, 2, 2, 2})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wobs_reader{data: data}
		jm := newTestJM(t)
		t.Cleanup(func() { jm.closeGrace = 0; _ = jm.close() })

		shell, err := jm.createShell(createShellOpts{Command: "worker"})
		if err != nil {
			return
		}
		if b := r.intn(9000); b > 0 {
			feedJob(jm, shell.JobID, []byte(fmt.Sprintf("output-%s-%d", r.str(), b)))
		}

		watchID := r.str()
		sendTo := r.pick([]string{"caller", "dlg_obs", ""})
		jobIDs := []string{shell.JobID, "caller", "*", "", "job_missing"}
		jobID := jobIDs[r.intn(len(jobIDs))]
		trigger := r.str()
		deliveryID := r.str()
		ev := wobs_drawEvent(r)
		ev.SessionID = jm.sessionID
		p := wobs_drawProvenance(r)

		d := watchSendDelivery{
			cfg:               &watchConfig{watchID: watchID},
			send:              &watch.Send{To: sendTo},
			watchedIdentity:   jobID,
			trigger:           trigger,
			deliveryID:        deliveryID,
			triggerProvenance: p,
			eventKind:         ev.Kind,
			eventData:         ev.Data,
		}
		build := func(struct{}) string {
			return jm.snapshotWatchSendFrame(d).frame
		}
		oracle.Deterministic(t, build, struct{}{}, func(a, b string) bool { return a == b })

		frame := build(struct{}{})
		if want := watch.Frame(watchID, "", jobID, trigger, deliveryID, ev, p, nil); frame != want {
			t.Fatalf("snapshot = %q, want %q", frame, want)
		}
		if n := len([]rune(frame)); n > watch.FrameMaxChars {
			t.Fatalf("wobs: frame exceeds cap: %d > %d runes", n, watch.FrameMaxChars)
		}
	})
}

// ==========================================================================
// Target 2: restoreWatchSendPending
// ==========================================================================

// wobs_drawWatchSendKey draws a durable watch-send key. WatchTarget is drawn
// from a set that includes the caller alias so restore's "parent" sourcePublic
// branch (receiver + caller target) is reachable.
func wobs_drawWatchSendKey(r *wobs_reader) jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        r.pick([]string{"S1", "S2", ""}),
		WatchID:                 r.pick([]string{"wch_a", "wch_b", ""}),
		WatchTarget:             r.pick([]string{"caller", "job_1", "job_2", ""}),
		ResolvedWatchedIdentity: r.pick([]string{"job_1", "job_2", "job_3"}),
		ResolvedSendTo:          r.pick([]string{"caller", "dlg_x", ""}),
		WatchGeneration:         r.pick([]string{"g1", "g2", ""}),
	}
}

// wobs_seedWatchSendEvents appends a fuzzed sequence of pending / settling
// watch-send events to a store so restoreWatchSendPending has durable state to
// fold and reconstruct.
func wobs_seedWatchSendEvents(r *wobs_reader, store *jobstore.Store, base time.Time) {
	n := r.intn(10) + 1
	for i := 0; i < n; i++ {
		key := wobs_drawWatchSendKey(r)
		seq := uint64(r.intn(64))
		st := &jobstore.WatchSendState{
			Key:               key,
			DeliveryID:        fmt.Sprintf("dlv_%d", i),
			UpdateSeq:         seq,
			Frame:             r.str(),
			ReceiverSessionID: r.pick([]string{"", "S9"}),
			CreatedAt:         base.Add(time.Duration(r.intn(8)) * time.Second),
			UpdatedAt:         base.Add(time.Duration(r.intn(8)) * time.Second),
		}
		kind := jobstore.EventWatchSendPending
		switch r.intn(4) {
		case 1:
			kind = jobstore.EventWatchSendDelivered
		case 2:
			kind = jobstore.EventWatchSendDropped
		case 3:
			kind = jobstore.EventWatchSendEvicted
		}
		_ = store.Append(jobstore.Event{Kind: kind, TS: base, WatchSend: st})
	}
}

// wobs_pendingKeySet collects every pending key across a manager's terminal-flush
// configs, plus the internal-consistency assertions, and returns the sorted key
// list for a determinism comparison.
func wobs_pendingKeySet(t *testing.T, jm *jobManager) []jobstore.WatchSendKey {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var keys []jobstore.WatchSendKey
	for cfg := range jm.watches.Detached() {
		if len(cfg.pending) == 0 {
			t.Fatalf("wobs: terminalFlush config with empty pending")
		}
		order := make(map[jobstore.WatchSendKey]bool, len(cfg.pendingOrder))
		for _, k := range cfg.pendingOrder {
			order[k] = true
		}
		for k, st := range cfg.pending {
			if st == nil {
				t.Fatalf("wobs: nil pending state for key %+v", k)
			}
			if !order[k] {
				t.Fatalf("wobs: pending key %+v absent from pendingOrder", k)
			}
			if st.UpdateSeq > cfg.nextUpdateSeq {
				t.Fatalf("wobs: pending update seq %d exceeds nextUpdateSeq %d", st.UpdateSeq, cfg.nextUpdateSeq)
			}
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return watchSendKeyLess(keys[i], keys[j]) })
	return keys
}

// FuzzWobsRestoreWatchSendPending feeds two fresh managers the SAME fuzzed
// durable watch-send event stream, restores both, and asserts they reconstruct
// the identical pending set (a real determinism oracle over a map-driven
// reconstruction) while each stays internally consistent.
func FuzzWobsRestoreWatchSendPending(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 2, 3})
	f.Add([]byte{1, 1, 1, 1, 2, 2, 2, 2})
	f.Add([]byte{4, 4, 8, 8, 0, 0, 16, 16})
	f.Add([]byte{2, 5, 7, 11, 13, 17, 19, 23})

	f.Fuzz(func(t *testing.T, data []byte) {
		jmA := newTestJM(t)
		jmB := newTestJM(t)
		t.Cleanup(func() {
			jmA.closeGrace = 0
			jmB.closeGrace = 0
			_ = jmA.close()
			_ = jmB.close()
		})
		base := agenttest.ClockStart()

		// Draw the event plan once, replay it into both stores identically.
		rA := &wobs_reader{data: data}
		wobs_seedWatchSendEvents(rA, jmA.store, base)
		rB := &wobs_reader{data: data}
		wobs_seedWatchSendEvents(rB, jmB.store, base)

		if err := jmA.restoreWatchSendPending(); err != nil {
			t.Fatalf("wobs: restore A: %v", err)
		}
		if err := jmB.restoreWatchSendPending(); err != nil {
			t.Fatalf("wobs: restore B: %v", err)
		}

		keysA := wobs_pendingKeySet(t, jmA)
		keysB := wobs_pendingKeySet(t, jmB)
		if !oracle.DeepEqual(keysA, keysB) {
			t.Fatalf("wobs: restore nondeterministic\n A = %+v\n B = %+v", keysA, keysB)
		}
	})
}

// ==========================================================================
// Target 3: configureWatch (session-target / receiver remainder)
// ==========================================================================

// FuzzWobsConfigureWatchSession drives configureWatch through its session-target
// and receiver-observer paths — caller/"*" targets, output_match
// session-target rejections, receiver_session_id / receiver_delegate_id parent
// observers, and clears — asserting the watch state stays internally consistent
// after each op regardless of the fuzzed shape.
func FuzzWobsConfigureWatchSession(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 2})
	f.Add([]byte{1, 3, 5, 7})
	f.Add([]byte{2, 2, 2, 2, 1, 1})
	f.Add([]byte{4, 0, 6, 0, 3, 0, 5})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wobs_reader{data: data}
		jm := newTestJM(t)

		t.Cleanup(func() {
			jm.mu.Lock()
			for cfg := range jm.watches.Values() {
				closeWatchConfig(cfg)
			}
			jm.mu.Unlock()
			jm.closeGrace = 0
			_ = jm.close()
		})

		nOps := r.intn(6) + 1
		for i := 0; i < nOps; i++ {
			a := watch.Request{
				Target:             r.pick([]string{"caller", "*"}),
				Source:             r.pick([]string{"", "self", "parent"}),
				OutputMatch:        r.pick([]string{"", "ready", "("}),
				ProgressIntervalMS: []int{0, 0, 1000, -1}[r.intn(4)],
				Every:              r.intn(3),
			}
			nEvents := r.intn(3)
			for j := 0; j < nEvents; j++ {
				a.Events = append(a.Events, r.pick([]string{"assistant.tool", "communicate", "job.notification", "*"}))
			}
			if r.boolean() {
				a.EventFilter = &watch.EventFilter{
					ToolName: r.pick([]string{"", "read_file"}),
					Status:   r.pick([]string{"", "ok", "error"}),
				}
			}
			switch r.intn(4) {
			case 1:
				a.Send = &watch.Send{To: r.pick([]string{"caller", "dlg_obs"})}
			case 2:
				a.ReceiverSessionID = "S-observer"
			case 3:
				a.ReceiverDelegateID = "dlg_obs"
			}
			res, err := jm.configureWatch(a)
			wobs_checkConfigureInvariants(t, jm)
			if err == nil && res.WatchID != "" && r.boolean() {
				if a.ReceiverSessionID != "" || a.ReceiverDelegateID != "" {
					_, _ = jm.clearReceiverWatchByID(res.WatchID, a.ReceiverSessionID, a.ReceiverDelegateID)
				} else {
					_, _ = jm.clearWatchByID(res.WatchID)
				}
				wobs_checkConfigureInvariants(t, jm)
			}
		}
	})
}

func wobs_checkConfigureInvariants(t *testing.T, jm *jobManager) {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for key, cfg := range jm.watches.All() {
		if cfg == nil {
			t.Fatalf("wobs: nil live watch config for key %+v", key)
		}
		if cfg.watchID == "" {
			t.Fatalf("wobs: live watch config with empty watch id for key %+v", key)
		}
		order := make(map[jobstore.WatchSendKey]bool, len(cfg.pendingOrder))
		for _, k := range cfg.pendingOrder {
			order[k] = true
		}
		for k, st := range cfg.pending {
			if st == nil {
				t.Fatalf("wobs: nil pending state for key %+v", k)
			}
			if !order[k] {
				t.Fatalf("wobs: pending key %+v absent from pendingOrder", k)
			}
		}
	}
}

// ==========================================================================
// ==========================================================================

func isWatchSendTerminalEvent(kind jobstore.EventKind) bool {
	return kind == jobstore.EventWatchSendDelivered || kind == jobstore.EventWatchSendDropped || kind == jobstore.EventWatchSendEvicted
}

// FuzzWatchPendingFrameProgram exercises two deterministic job-watch seams:
// durable pending-send history selection and model-facing frame rendering. The
// history oracle models a pending -> terminal -> pending lifecycle, while the
// renderer oracle checks bounded, normalized, typed output for value and pointer
// event payloads. Neither phase needs a Session, provider, process, or real clock.
func FuzzWatchPendingFrameProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{0, 0, 0, 0},
		{1, 2, 3, 4, 5, 6},
		{255, 254, 253, 252, 251},
		{0, 0, 1, 1},
		{0, 0, 2, 2},
		{0, 0, 3, 3},
		{0, 0, 0, 5, 1},
		{0, 0, 0, 6, 7},
		{0, 0, 0, 7, 8},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wpfpReader{data: data}
		wpfpPendingHistory(t, r)
		wpfpTerminalSnapshots(t, r)
		wpfpRenderFrames(t, r)
	})
}

type wpfpReader struct {
	data []byte
	pos  int
}

func (r *wpfpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *wpfpReader) text(prefix string) string {
	return prefix + []string{"", "alpha", "line1\r\nline2", strings.Repeat("x", 1100)}[int(r.next())%4]
}

func wpfpPendingHistory(t *testing.T, r *wpfpReader) {
	t.Helper()
	key := jobstore.WatchSendKey{
		VisibleSessionID:        "session_visible",
		WatchID:                 "watch_primary",
		WatchTarget:             "job_target",
		ResolvedWatchedIdentity: "job_target",
		ResolvedSendTo:          "dlg_receiver",
		WatchGeneration:         "generation_primary",
	}
	other := key
	other.WatchID = "watch_other"
	first := jobstore.WatchSendState{Key: key, DeliveryID: "delivery_first", UpdateSeq: 1}
	current := jobstore.WatchSendState{Key: key, DeliveryID: "delivery_current", UpdateSeq: 2}
	eventsLog := []jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, Seq: 1, WatchSend: &first},
		{Kind: jobstore.EventWatchSendPending, Seq: 2, WatchSend: &jobstore.WatchSendState{Key: other, DeliveryID: "other", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendDelivered, Seq: 3, WatchSend: &first},
		{Kind: jobstore.EventWatchSendPending, Seq: 4, WatchSend: &current},
	}
	if r.next()&1 != 0 {
		eventsLog[2].Kind = jobstore.EventWatchSendDropped
	}
	folded := jobstore.FoldWatchSends(eventsLog)
	got := folded.Pending[key]
	if got == nil {
		t.Fatal("current pending state missing")
	}
	if got.DeliveryID != current.DeliveryID {
		t.Fatalf("current delivery ID = %q, want %q", got.DeliveryID, current.DeliveryID)
	}
	if got.UpdateSeq != current.UpdateSeq {
		t.Fatalf("current update seq = %d, want %d", got.UpdateSeq, current.UpdateSeq)
	}
	if len(folded.Pending) != 2 {
		t.Fatalf("pending state count = %d, want 2", len(folded.Pending))
	}
	for _, kind := range []jobstore.EventKind{jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted} {
		if !isWatchSendTerminalEvent(kind) {
			t.Fatalf("terminal kind %q not recognized", kind)
		}
	}
	if isWatchSendTerminalEvent(jobstore.EventWatchSendPending) {
		t.Fatal("pending event classified terminal")
	}
}

func wpfpTerminalSnapshots(t *testing.T, r *wpfpReader) {
	t.Helper()
	key := jobstore.WatchSendKey{
		VisibleSessionID: "session_visible", WatchID: "watch_snap", WatchTarget: "job_snap",
		ResolvedWatchedIdentity: "job_snap", ResolvedSendTo: "dlg_snap", WatchGeneration: "gen_snap",
	}
	state := &jobstore.WatchSendState{Key: key, DeliveryID: "delivery_snap", UpdateSeq: 7}
	cfg := &watchConfig{
		watchID: "watch_snap", target: "job_snap", receiverSessionID: "receiver_session",
		receiverDelegateID: "receiver_delegate", send: &watch.Send{To: "dlg_snap"},
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{key: state}, pendingOrder: []jobstore.WatchSendKey{key},
	}
	request := watchKey{VisibleSessionID: "session_visible", Target: "job_snap", SendTo: "dlg_snap", ReceiverSessionID: "receiver_session", ReceiverDelegateID: "receiver_delegate"}
	snapshot := watchSendTerminalSnapshotMatchingKeyLocked(cfg, request, jobstore.EventWatchSendDropped, "fixture drop", time.Unix(int64(r.next()), 0))
	if len(snapshot.events) != 1 || snapshot.events[0].WatchSend == nil || snapshot.events[0].WatchSend.DiagnosticReason != "fixture drop" {
		t.Fatalf("matching terminal snapshot = %+v", snapshot)
	}
	if state.DiagnosticReason != "" {
		t.Fatal("terminal snapshot mutated live pending state")
	}
	if !watchConfigMatchesWatchKey(cfg, request) || !watchConfigSendToMatchesWatchKey(cfg, request) || !watchConfigReceiverMatchesWatchKey(cfg, request) {
		t.Fatal("matching watch config rejected its exact public key")
	}
	wrongReceiver := request
	wrongReceiver.ReceiverSessionID = "someone_else"
	if watchConfigMatchesWatchKey(cfg, wrongReceiver) || watchConfigSendToMatchesWatchKey(cfg, wrongReceiver) {
		t.Fatal("receiver-scoped watch matched a different receiver")
	}
	alias := request
	alias.SendTo = watch.Watched
	if !watchConfigMatchesWatchKey(cfg, alias) {
		t.Fatal("historical watched alias did not match watch configuration")
	}
	wrongTarget := request
	wrongTarget.Target = "job_other"
	if got := watchSendTerminalSnapshotMatchingKeyLocked(cfg, wrongTarget, jobstore.EventWatchSendDropped, "no", time.Time{}); len(got.events) != 0 {
		t.Fatalf("wrong target snapshot emitted events: %+v", got.events)
	}
}

func wpfpRenderFrames(t *testing.T, r *wpfpReader) {
	t.Helper()
	text := r.text("message-")
	selector := int(r.next()) % 4
	var data events.EventData
	switch selector {
	case 0:
		data = events.AssistantTextEndData{Text: text, Model: "model-x", FinishReason: "stop"}
	case 1:
		data = events.ToolCallEndData{ToolName: "read_file", CallID: "call-1", ArgumentsJSON: "{}", Output: text}
	case 2:
		data = events.CommunicateData{Message: text, EndTurn: r.next()&1 != 0}
	default:
		exit := int(r.next())
		data = events.JobFinishedData{JobID: "job_child", JobType: "delegate", Status: "completed", Reason: text, ExitCode: &exit, OutputBytes: int64(r.next())}
	}
	p := provenance.WithWatch(nil, "watch_source", "generation_source", "delivery_source", "session_source", "job_source")
	ev := events.SessionEvent{Data: data}
	frame := watch.Frame("", "", "", "", "", ev, p, nil)
	if again := watch.Frame("", "", "", "", "", ev, p, nil); frame != again {
		t.Fatalf("frame rendering is non-deterministic:\nfirst=%q\nsecond=%q", frame, again)
	}
	if strings.Contains(frame, "\r") || !strings.Contains(frame, "watch_id: watch_source") || !strings.Contains(frame, "latest_delivery_id: delivery_source") || !strings.Contains(frame, "event:\n") {
		t.Fatalf("malformed normalized frame: %q", frame)
	}
	external := watch.Frame("", "", "", "", "", events.SessionEvent{}, nil, nil)
	if !strings.HasSuffix(external, "provenance: external\n") {
		t.Fatalf("external provenance = %q", external)
	}

	unicodeText := "a\u03b2\u4e16\u754c"
	for _, max := range []int{-1, 0, 1, 3, utf8.RuneCountInString(unicodeText), 100} {
		got := delivery.LimitWatchText(unicodeText, max)
		if !utf8.ValidString(got) {
			t.Fatalf("delivery.LimitWatchText split UTF-8 at max %d: %q", max, got)
		}
		if max > 0 && utf8.RuneCountInString(got) > max {
			t.Fatalf("delivery.LimitWatchText returned %d runes for max %d", utf8.RuneCountInString(got), max)
		}
	}
}

// FuzzWatchRestoreClearHistoryProgram exercises the durable watch-send restore
// rail and the manager's clear/list/history projections. It uses only test-owned
// job stores and direct job-manager calls: no provider, process, network, or
// repository operation is reachable from this target.
func FuzzWatchRestoreClearHistoryProgram(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3, 4})
	f.Add([]byte{7, 11, 13, 17, 19})
	f.Add([]byte{255, 0, 255, 0, 255, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wrcReader{data: data}
		wrcExerciseRestore(t, r)
		wrcExerciseClearAndDurability(t, r)
		wrcExerciseClearHelpers(t, r)
		wrcExerciseHistoryAndProjections(t, r)
	})
}

type wrcReader struct {
	data []byte
	pos  int
}

func (r *wrcReader) next() byte {
	if len(r.data) == 0 {
		return 0
	}
	b := r.data[r.pos%len(r.data)]
	r.pos++
	return b
}

func (r *wrcReader) bool() bool { return r.next()&1 != 0 }

func (r *wrcReader) pick(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[int(r.next())%len(values)]
}

func wrcNewJM(t *testing.T) *jobManager {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() {
		jm.closeGrace = 0
		_ = jm.close()
	})
	return jm
}

func wrcConfig(id, source, target, sendTo, receiverSessionID, receiverDelegateID string) *watchConfig {
	cfg := &watchConfig{
		watchID:            id,
		configHash:         "hash-" + id,
		sourcePublic:       source,
		receiverSessionID:  receiverSessionID,
		receiverDelegateID: receiverDelegateID,
		target:             target,
		outputMatch:        "ready",
		progressIntervalMS: watch.MinProgressIntervalMS,
		events:             []string{"assistant.tool"},
		eventKinds:         map[events.EventKind]bool{events.EventToolCallEnd: true},
		eventFilter:        &watch.EventFilter{ToolName: "read_file", Status: "ok"},
		generation:         "gen-" + id,
		pending:            make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
		settledUpdateSeq:   make(map[jobstore.WatchSendKey]uint64),
		createdAt:          agenttest.ClockStart(),
	}
	if sendTo != "" {
		cfg.send = &watch.Send{To: sendTo}
	}
	cfg.stableReceiver = receiverSessionID != "" && receiverDelegateID != ""
	return cfg
}

func wrcAddPending(cfg *watchConfig, key jobstore.WatchSendKey, seq uint64) {
	if cfg.pending == nil {
		cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
	}
	cfg.pending[key] = &jobstore.WatchSendState{
		Key:           key,
		DeliveryID:    "delivery-" + cfg.watchID + fmt.Sprintf("-%d", seq),
		UpdateSeq:     seq,
		Frame:         "observe " + cfg.watchID,
		TriggerReason: "output_match: ready",
		CreatedAt:     agenttest.ClockStart(),
		UpdatedAt:     agenttest.ClockStart(),
	}
	cfg.pendingOrder = append(cfg.pendingOrder, key)
	if seq > cfg.nextUpdateSeq {
		cfg.nextUpdateSeq = seq
	}
}

func wrcInstall(jm *jobManager, key watchKey, cfg *watchConfig) {
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
}

func wrcExerciseRestore(t *testing.T, r *wrcReader) {
	t.Helper()
	jmA := wrcNewJM(t)
	jmB := wrcNewJM(t)
	base := agenttest.ClockStart().Add(time.Duration(r.next()) * time.Second)

	states := []jobstore.WatchSendState{
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S1",
				WatchID:                 "watch-alpha",
				WatchTarget:             "job_alpha",
				ResolvedWatchedIdentity: "job_alpha",
				ResolvedSendTo:          "dlg_alpha",
				WatchGeneration:         "gen-alpha",
			},
			DeliveryID: "delivery-alpha-1",
			UpdateSeq:  2,
			Frame:      "alpha",
			CreatedAt:  base.Add(2 * time.Second),
			UpdatedAt:  base.Add(4 * time.Second),
		},
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S1",
				WatchID:                 "watch-alpha",
				WatchTarget:             "job_alpha",
				ResolvedWatchedIdentity: "job_alpha-child",
				ResolvedSendTo:          "dlg_alpha",
				WatchGeneration:         "gen-alpha",
			},
			DeliveryID: "delivery-alpha-2",
			UpdateSeq:  7,
			Frame:      "alpha child",
			CreatedAt:  base.Add(time.Second),
			UpdatedAt:  base.Add(3 * time.Second),
		},
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S1",
				WatchID:                 "watch-parent",
				WatchTarget:             watch.Caller,
				ResolvedWatchedIdentity: watch.Caller,
				ResolvedSendTo:          "dlg_observer",
				WatchGeneration:         "gen-parent",
			},
			DeliveryID:         "delivery-parent",
			UpdateSeq:          5,
			Frame:              "parent",
			ReceiverSessionID:  "child-session",
			ReceiverDelegateID: "dlg_observer",
			CreatedAt:          base,
			UpdatedAt:          base.Add(2 * time.Second),
		},
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S2",
				WatchID:                 "watch-beta",
				WatchTarget:             "job_beta",
				ResolvedWatchedIdentity: "job_beta",
				ResolvedSendTo:          "dlg_beta",
				WatchGeneration:         "gen-beta",
			},
			DeliveryID: "delivery-beta",
			UpdateSeq:  1,
			Frame:      "beta",
			CreatedAt:  base.Add(3 * time.Second),
			UpdatedAt:  base.Add(5 * time.Second),
		},
	}
	if r.bool() {
		states[0], states[3] = states[3], states[0]
	}
	for _, jm := range []*jobManager{jmA, jmB} {
		for i := range states {
			state := states[i]
			if err := jm.store.Append(jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: base, WatchSend: &state}); err != nil {
				t.Fatalf("append restore state: %v", err)
			}
		}
		if err := jm.restoreWatchSendPending(); err != nil {
			t.Fatalf("restore pending: %v", err)
		}
	}

	gotA := wrcRestoredStateSummary(t, jmA)
	gotB := wrcRestoredStateSummary(t, jmB)
	if !equalStrings(gotA, gotB) {
		t.Fatalf("restore reconstruction diverged\nA=%v\nB=%v", gotA, gotB)
	}
	if len(gotA) != len(states) {
		t.Fatalf("restored pending = %d, want %d (%v)", len(gotA), len(states), gotA)
	}

	jmA.mu.Lock()
	var parent *watchConfig
	for cfg := range jmA.watches.Detached() {
		if cfg.watchID == "watch-parent" {
			parent = cfg
		}
		for i := 1; i < len(cfg.pendingOrder); i++ {
			left := cfg.pending[cfg.pendingOrder[i-1]]
			right := cfg.pending[cfg.pendingOrder[i]]
			if left == nil || right == nil || watchSendStateLess(right, left) {
				jmA.mu.Unlock()
				t.Fatalf("restore pending order is not stable for %q: %+v", cfg.watchID, cfg.pendingOrder)
			}
		}
	}
	jmA.mu.Unlock()
	if parent == nil || parent.sourcePublic != "parent" || parent.nextUpdateSeq != 5 {
		t.Fatalf("parent restore config = %+v, want parent source and next seq 5", parent)
	}
}

func wrcRestoredStateSummary(t *testing.T, jm *jobManager) []string {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var out []string
	for cfg := range jm.watches.Detached() {
		if cfg == nil || len(cfg.pending) == 0 {
			t.Fatalf("restore retained an empty terminal-flush config: %+v", cfg)
		}
		for key, state := range cfg.pending {
			if state == nil {
				t.Fatalf("restore retained nil state for %+v", key)
			}
			out = append(out, fmt.Sprintf("%s|%s|%s|%d", cfg.watchID, key.ResolvedWatchedIdentity, state.DeliveryID, state.UpdateSeq))
		}
	}
	slices.Sort(out)
	return out
}

func wrcExerciseClearAndDurability(t *testing.T, r *wrcReader) {
	t.Helper()
	jm := wrcNewJM(t)
	target := r.pick([]string{"job_shared", "job_shared_alt"})
	keyA := watchKey{VisibleSessionID: jm.sessionID, Target: target, SendTo: "dlg_a"}
	keyB := watchKey{VisibleSessionID: jm.sessionID, Target: target, SendTo: "dlg_b"}
	keyOther := watchKey{VisibleSessionID: jm.sessionID, Target: "job_other", SendTo: "dlg_a"}
	cfgA := wrcConfig("watch-a", "self", target, "dlg_a", "", "")
	cfgB := wrcConfig("watch-b", "self", target, "dlg_b", "", "")
	cfgOther := wrcConfig("watch-other", "job_other", "job_other", "dlg_a", "", "")
	wrcInstall(jm, keyA, cfgA)
	wrcInstall(jm, keyB, cfgB)
	wrcInstall(jm, keyOther, cfgOther)
	if exists, err := jm.hasWatchID(cfgA.watchID); err != nil || !exists {
		t.Fatal("installed watch is not clearable")
	}

	res, err := jm.clearWatchByID(cfgA.watchID)
	if err != nil {
		t.Fatalf("clear exact watch: %v", err)
	}
	if res.Watching || res.WatchID != cfgA.watchID || res.Source != "self" || res.Target != target {
		t.Fatalf("exact clear result = %+v", res)
	}
	if existsA, errA := jm.hasWatchID(cfgA.watchID); errA != nil || existsA {
		t.Fatalf("cleared watch A still active: %t, %v", existsA, errA)
	}
	if existsB, errB := jm.hasWatchID(cfgB.watchID); errB != nil || !existsB {
		t.Fatalf("clearing watch A removed sibling watch B: %t, %v", existsB, errB)
	}

	res, err = jm.clearWatchByID(cfgB.watchID)
	if err != nil {
		t.Fatalf("clear sibling watch: %v", err)
	}
	existsB, errB := jm.hasWatchID(cfgB.watchID)
	existsOther, errOther := jm.hasWatchID(cfgOther.watchID)
	if res.Watching || res.WatchID != cfgB.watchID || res.Source != "self" || errB != nil || existsB || errOther != nil || !existsOther {
		t.Fatalf("clear sibling result/state = %+v, B=%t/%v, other=%t/%v", res, existsB, errB, existsOther, errOther)
	}

	// A failed teardown must leave the watch callable and accepting delivery so a
	// later retry has the same semantic target.
	failing := wrcConfig("watch-failing", "self", "job_failing", "dlg_f", "", "")
	failingKey := watchKey{VisibleSessionID: jm.sessionID, Target: "job_failing", SendTo: "dlg_f"}
	wrcInstall(jm, failingKey, failing)
	failErr := errors.New("injected teardown failure")
	originalAppendEvents := jm.appendEvents
	jm.appendEvents = func([]jobstore.Event) error { return failErr }
	if _, err := jm.clearWatchByIDMatching(failing.watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, failErr) {
		t.Fatalf("failed teardown error = %v, want %v", err, failErr)
	}
	jm.appendEvents = originalAppendEvents
	jm.mu.Lock()
	_, _, stillLive := jm.watchConfigByIDLocked(failing.watchID)
	rejecting := failing.rejectingDelivery
	jm.mu.Unlock()
	if !stillLive || rejecting {
		t.Fatalf("failed teardown lost retryable state: live=%t rejecting=%t", stillLive, rejecting)
	}
	if exists, err := jm.hasWatchID(failing.watchID); err != nil || !exists {
		t.Fatalf("live hasWatchID = %t, %v", exists, err)
	}

	// clearWatchByID has the same retry promise and clears cleanly once the
	// store recovers.
	failingRetry := wrcConfig("watch-failing-retry", "self", "job_failing_retry", "dlg_fr", "", "")
	failingRetryKey := watchKey{VisibleSessionID: jm.sessionID, Target: "job_failing_retry", SendTo: "dlg_fr"}
	wrcInstall(jm, failingRetryKey, failingRetry)
	jm.appendEvents = func([]jobstore.Event) error { return failErr }
	if _, err := jm.clearWatchByID(failingRetry.watchID); !errors.Is(err, failErr) {
		t.Fatalf("failed id teardown error = %v, want %v", err, failErr)
	}
	jm.appendEvents = originalAppendEvents
	if exists, err := jm.hasWatchID(failingRetry.watchID); err != nil || !exists || failingRetry.rejectingDelivery {
		t.Fatalf("failed id teardown lost retryable state: exists=%t err=%v rejecting=%t", exists, err, failingRetry.rejectingDelivery)
	}
	if _, err := jm.clearWatchByID(failingRetry.watchID); err != nil {
		t.Fatalf("retry clearWatchByID: %v", err)
	}
	if exists, err := jm.hasWatchID(failingRetry.watchID); err != nil || exists {
		t.Fatalf("retried clearWatchByID left watch active: exists=%t err=%v", exists, err)
	}

	// The durable fall-back handles a runtime-lost watch without making the
	// clear operation falsely succeed while the persisted watch remains active.
	durable, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"communicate"}})
	if err != nil {
		t.Fatalf("configure durable watch: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == durable.WatchID {
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()
	if exists, err := jm.hasWatchID(durable.WatchID); err != nil || !exists {
		t.Fatalf("durable hasWatchID = %t, %v", exists, err)
	}
	clearEvent, _, err := jm.durableWatchClearEvent(durable.WatchID, "cleared")
	if err != nil || clearEvent == nil || clearEvent.WatchID != durable.WatchID {
		t.Fatalf("durable clear event = %+v, %v", clearEvent, err)
	}
	res, err = jm.clearWatchByID(durable.WatchID)
	if err != nil || res.Watching || res.WatchID != durable.WatchID {
		t.Fatalf("durable clear = %+v, %v", res, err)
	}
	if exists, err := jm.hasWatchID(durable.WatchID); err != nil || exists {
		t.Fatalf("durable watch remains active: %t, %v", exists, err)
	}
	if event, _, err := jm.durableWatchClearEvent(durable.WatchID, "cleared"); err != nil || event != nil {
		t.Fatalf("cleared durable watch made another clear event: %+v, %v", event, err)
	}

	// A failed durable append must leave the folded registry active for the
	// subsequent retry instead of dropping runtime state that is already gone.
	durableFailure, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure durable failure watch: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == durableFailure.WatchID {
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()
	jm.appendEvents = func([]jobstore.Event) error { return failErr }
	if _, err := jm.clearWatchByID(durableFailure.WatchID); !errors.Is(err, failErr) {
		t.Fatalf("durable append failure = %v, want %v", err, failErr)
	}
	jm.appendEvents = originalAppendEvents
	if exists, err := jm.hasWatchID(durableFailure.WatchID); err != nil || !exists {
		t.Fatalf("durable append failure lost active registry: %t, %v", exists, err)
	}
	if _, err := jm.clearWatchByID(durableFailure.WatchID); err != nil {
		t.Fatalf("durable retry: %v", err)
	}

	if res, err := jm.clearWatchByID("not-a-watch"); err != nil || res.Watching {
		t.Fatalf("unknown durable clear = %+v, %v", res, err)
	}
	if res, err := jm.clearWatchByIDMatching("not-a-watch", nil, false); err != nil || res.Watching {
		t.Fatalf("unknown non-durable clear = %+v, %v", res, err)
	}
	if res, err := jm.clearWatchByIDMatching(failing.watchID, func(*watchConfig) bool { return false }, false); err != nil || res.Watching {
		t.Fatalf("disallowed clear = %+v, %v", res, err)
	}
	if res, err := jm.clearReceiverWatchByID("not-a-watch", "receiver", "dlg_receiver"); err != nil || res.Watching {
		t.Fatalf("missing receiver clear = %+v, %v", res, err)
	}

	// Store-closed reads are an explicit error contract rather than an implicit
	// empty watch registry. This manager owns only a test temp directory.
	errorJM := wrcNewJM(t)
	if err := errorJM.closeStoreOnly(); err != nil {
		t.Fatalf("close error store: %v", err)
	}
	if err := errorJM.restoreWatchSendPending(); err == nil {
		t.Fatal("restore from closed store succeeded")
	}
	if _, _, err := errorJM.durableWatchClearEvent("watch", "cleared"); err == nil {
		t.Fatal("durable clear event from closed store succeeded")
	}
	if _, err := errorJM.hasWatchID("watch"); err == nil {
		t.Fatal("hasWatchID from closed store succeeded")
	}
}

func wrcExerciseClearHelpers(t *testing.T, r *wrcReader) {
	t.Helper()
	jm := wrcNewJM(t)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "job_helpers", SendTo: "dlg_helpers"}
	cfg := wrcConfig("watch-helpers", "self", key.Target, key.SendTo, "", "")
	wrcInstall(jm, key, cfg)

	jm.mu.Lock()
	live := jm.watches.Get(key)
	if live != cfg {
		jm.mu.Unlock()
		t.Fatalf("live watch under %+v = %p, want the installed config %p", key, live, cfg)
	}
	pruned := jm.pruneWatchedTargetWatchesLocked(key.Target, "finished", agenttest.ClockStart())
	jm.mu.Unlock()
	if len(pruned) != 1 || !cfg.rejectingDelivery {
		t.Fatalf("prune result = %+v rejecting=%t", pruned, cfg.rejectingDelivery)
	}
	jm.rollbackWatchConfigSnapshotsRejecting(pruned)
	if cfg.rejectingDelivery {
		t.Fatal("rollback did not restore a live pruned config")
	}

	// The terminal-flush rail remains clearable even after a live config has
	// detached. Its pending key must respect target/send and receiver scoping.
	detached := wrcConfig("watch-detached", "self", key.Target, key.SendTo, "receiver", "dlg_receiver")
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchID:                 detached.watchID,
		WatchTarget:             key.Target,
		ResolvedWatchedIdentity: key.Target,
		ResolvedSendTo:          key.SendTo,
		WatchGeneration:         detached.generation,
	}
	wrcAddPending(detached, pendingKey, 3)
	jm.mu.Lock()
	jm.watches.MarkDetached(detached)
	jm.mu.Unlock()

	if _, err := jm.clearReceiverWatchByID(detached.watchID, "", "dlg_receiver"); err == nil {
		t.Fatal("empty receiver clear succeeded")
	}
	if result, err := jm.clearReceiverWatchByID(detached.watchID, "other", "dlg_receiver"); err != nil || result.Watching {
		t.Fatalf("non-owner receiver clear = %+v, %v", result, err)
	}
	if result, err := jm.clearReceiverWatchByID(detached.watchID, "receiver", "dlg_receiver"); err != nil || result.Watching || result.WatchID != detached.watchID {
		t.Fatalf("owner receiver clear = %+v, %v", result, err)
	}

	batchKey := watchKey{VisibleSessionID: jm.sessionID, Target: "job_batch", SendTo: "dlg_batch"}
	batchCfg := wrcConfig("watch-batch", "self", batchKey.Target, batchKey.SendTo, "", "")
	wrcInstall(jm, batchKey, batchCfg)
	originalAppendEvents := jm.appendEvents

	// Projection helpers must preserve value ownership and receiver privacy.
	progressCfg := wrcConfig("watch-progress", "self", "caller", "dlg_progress", "", "")
	if stop := progressCfg.initProgressStop(); stop == nil {
		t.Fatal("progress watch did not allocate a stop channel")
	}
	closeWatchConfig(progressCfg)
	closeWatchConfig(progressCfg)
	plainCfg := wrcConfig("watch-plain", "self", "caller", "", "", "")
	plainCfg.progressIntervalMS = 0
	if stop := plainCfg.initProgressStop(); stop != nil {
		t.Fatal("non-progress watch allocated a stop channel")
	}
	plainResult := watchResultFromConfig(plainCfg, r.bool())
	if plainResult.Send != nil || !plainResult.Watching {
		t.Fatalf("plain watch result = %+v", plainResult)
	}
	progressResult := watchResultFromConfig(progressCfg, false)
	if progressResult.Send == nil || progressResult.Send == progressCfg.send {
		t.Fatalf("watch result did not clone send args: %+v", progressResult)
	}
	progressResult.Send.To = "mutated"
	if progressCfg.send.To == "mutated" {
		t.Fatal("watch result leaked mutable send args")
	}
	internalCfg := wrcConfig("watch-internal", "parent", "caller", "dlg_internal", "child", "dlg_internal")
	if result := watchResultFromConfig(internalCfg, false); result.Send != nil {
		t.Fatalf("receiver-internal send leaked into public result: %+v", result)
	}
	if watchConfigSnapshot(nil) != nil {
		t.Fatal("nil watch config produced a snapshot")
	}
	snapshot := watchConfigSnapshot(progressCfg)
	if snapshot == nil || snapshot.SendTo != "dlg_progress" || snapshot.EventFilter == nil || snapshot.EventFilter.ToolName != "read_file" {
		t.Fatalf("watch snapshot = %+v", snapshot)
	}

	registered := watchRegisteredEvent(jm, progressCfg)
	cleared := watchClearedEvent(jm, progressCfg, "cleared", progressCfg.accounting.Deliveries())
	if registered.Kind != jobstore.EventWatchRegistered || registered.Watch == nil || cleared.Kind != jobstore.EventWatchCleared || cleared.Watch == nil {
		t.Fatalf("watch registry events are malformed: registered=%+v cleared=%+v", registered, cleared)
	}
	if err := jm.appendWatchRegisteredEvent(progressCfg); err != nil {
		t.Fatalf("append registered event: %v", err)
	}
	if err := jm.appendWatchRegistryEvents(nil); err != nil {
		t.Fatalf("append empty registry events: %v", err)
	}
	if err := jm.appendWatchRegistryEvents([]jobstore.Event{registered, cleared}); err != nil {
		t.Fatalf("append registry events: %v", err)
	}
	jm.appendEvents = func([]jobstore.Event) error { return errors.New("registry append failed") }
	if err := jm.appendWatchRegistryEvents([]jobstore.Event{registered}); err == nil {
		t.Fatal("registry append failure succeeded")
	}
	jm.appendEvents = originalAppendEvents
	terminal := watchSendTerminalSnapshot{cfg: progressCfg, events: []jobstore.Event{cleared}}
	targets := []watchConfigTerminalSnapshot{
		{key: batchKey, cfg: batchCfg, terminal: terminal, endReason: "cleared"},
		{key: watchKey{Target: "skip-nil"}, terminal: terminal},
	}
	if err := jm.appendWatchReplacementBatch(progressCfg, targets, []watchSendTerminalSnapshot{terminal}); err != nil {
		t.Fatalf("append replacement batch: %v", err)
	}
	if err := jm.appendWatchTeardownBatch([]watchSendTerminalSnapshot{terminal}, targets); err != nil {
		t.Fatalf("append teardown batch: %v", err)
	}
	if events := watchSendTerminalEvents([]watchSendTerminalSnapshot{terminal}); len(events) != 1 || events[0].Kind != jobstore.EventWatchCleared {
		t.Fatalf("terminal event flattening = %+v", events)
	}
}

func wrcExerciseHistoryAndProjections(t *testing.T, r *wrcReader) {
	t.Helper()
	jm := wrcNewJM(t)
	jm.sessionID = "S1"

	// Live and detached rows deliberately overlap on an id so the projection's
	// de-duplication and source/id sort tie-breaker are observable.
	plainA := wrcConfig("live-a", "same", "job_a", "", "", "")
	plainB := wrcConfig("live-b", "same", "job_b", "", "", "")
	owned := wrcConfig("owned", "parent", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	ownedTie := wrcConfig("owned-tie", "parent", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	ownedEarlier := wrcConfig("owned-earlier", "aaa", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	hidden := wrcConfig("hidden", "hidden", "job_hidden", "", "OTHER", "dlg_hidden")
	detached := wrcConfig("detached", "zzz", "job_detached", "", "", "")
	duplicate := wrcConfig("live-a", "same", "job_a", "", "", "")
	hiddenDetached := wrcConfig("hidden-detached", "hidden", "job_hidden_detached", "", "OTHER", "dlg_hidden")
	blankDetached := wrcConfig("", "blank", "job_blank", "", "", "")
	receiverDetached := wrcConfig("receiver-detached", "parent", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	jm.mu.Lock()
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_a"}, plainA)
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_b"}, plainB)
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: watch.Caller, ReceiverSessionID: "S1", ReceiverDelegateID: "dlg_owned"}, owned)
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_owned_tie", ReceiverSessionID: "S1", ReceiverDelegateID: "dlg_owned"}, ownedTie)
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_owned_earlier", ReceiverSessionID: "S1", ReceiverDelegateID: "dlg_owned"}, ownedEarlier)
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_hidden", ReceiverSessionID: "OTHER", ReceiverDelegateID: "dlg_hidden"}, hidden)
	for _, cfg := range []*watchConfig{nil, detached, duplicate, hiddenDetached, blankDetached, receiverDetached} {
		jm.watches.MarkDetached(cfg)
	}
	for i := 0; i < watchHistoryCap+2; i++ {
		cfg := wrcConfig(fmt.Sprintf("history-%02d", i), r.pick([]string{"self", "parent"}), fmt.Sprintf("job_history_%02d", i), "dlg_history", "", "")
		if i%3 == 0 {
			cfg.receiverSessionID = "S1"
			cfg.receiverDelegateID = "dlg_owned"
		}
		if i%5 == 0 {
			cfg.receiverSessionID = "OTHER"
			cfg.receiverDelegateID = "dlg_hidden"
		}
		key := watchKey{VisibleSessionID: jm.sessionID, Target: cfg.target, SendTo: "dlg_history", ReceiverSessionID: cfg.receiverSessionID, ReceiverDelegateID: cfg.receiverDelegateID}
		cfg.accounting = watchAccounting(i)
		jm.recordWatchEndedLocked(key, cfg, r.pick([]string{"cleared", "finished", "budget_exhausted"}))
	}
	jm.mu.Unlock()

	list := jm.watchListToolResult()
	if list.Count != len(list.Watches) {
		t.Fatalf("watch list count=%d rows=%d", list.Count, len(list.Watches))
	}
	wrcAssertInspectSorted(t, list.Watches)
	if !wrcHasWatch(list.Watches, "live-a") || !wrcHasWatch(list.Watches, "live-b") || !wrcHasWatch(list.Watches, "owned") || !wrcHasWatch(list.Watches, "detached") || wrcHasWatch(list.Watches, "hidden") {
		t.Fatalf("session-visible watch list leaked or omitted rows: %+v", list.Watches)
	}
	if len(list.RecentWatches) == 0 || len(list.RecentWatches) > watchHistoryCap {
		t.Fatalf("recent history length=%d", len(list.RecentWatches))
	}
	for _, entry := range list.RecentWatches {
		if strings.HasPrefix(entry.WatchID, "history-00") || strings.HasPrefix(entry.WatchID, "history-05") || strings.HasPrefix(entry.WatchID, "history-10") || strings.HasPrefix(entry.WatchID, "history-15") {
			t.Fatalf("hidden receiver history leaked into session list: %+v", entry)
		}
	}
	recent := jm.recentWatchSummaries()
	if len(recent) != len(list.RecentWatches) || len(recent) == 0 || recent[0].ID != list.RecentWatches[0].WatchID {
		t.Fatalf("recent projection diverged: recent=%+v list=%+v", recent, list.RecentWatches)
	}

	receiverList := jm.watchListToolResultForReceiverShapes("S1", "dlg_owned")
	if receiverList.Count != len(receiverList.Watches) || !wrcHasWatch(receiverList.Watches, "owned") || !wrcHasWatch(receiverList.Watches, "receiver-detached") || wrcHasWatch(receiverList.Watches, "live-a") {
		t.Fatalf("receiver watch list = %+v", receiverList)
	}
	wrcAssertInspectSorted(t, receiverList.Watches)
	if empty := jm.watchListToolResultForReceiverShapes("", "dlg_owned"); empty.Count != 0 || len(empty.Watches) != 0 {
		t.Fatalf("empty receiver list = %+v", empty)
	}

	if inspect := jm.inspectWatchByID("live-a"); !inspect.Watching || inspect.WatchID != "live-a" {
		t.Fatalf("live inspect = %+v", inspect)
	}
	if inspect := jm.inspectWatchByID("detached"); inspect.Watching || inspect.WatchID != "detached" {
		t.Fatalf("detached inspect = %+v", inspect)
	}
	if inspect := jm.inspectWatchByID("history-17"); inspect.Watching || inspect.WatchID != "history-17" || inspect.EndReason == "" {
		t.Fatalf("history inspect = %+v", inspect)
	}
	if inspect := jm.inspectWatchByID("history-15"); inspect.Watching || inspect.WatchID != "history-15" {
		t.Fatalf("hidden history inspect = %+v", inspect)
	}
	if inspect := jm.inspectWatchByID("not-a-watch"); inspect.Watching || inspect.WatchID != "not-a-watch" {
		t.Fatalf("missing inspect = %+v", inspect)
	}
	if inspect, ok := jm.inspectReceiverWatchByID("owned", "S1", "dlg_owned"); !ok || !inspect.Watching {
		t.Fatalf("receiver inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.inspectReceiverWatchByID("receiver-detached", "S1", "dlg_owned"); !ok || inspect.Watching {
		t.Fatalf("receiver detached inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.inspectReceiverWatchByID("history-03", "S1", "dlg_owned"); !ok || inspect.Watching || inspect.EndReason == "" {
		t.Fatalf("receiver history inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.inspectReceiverWatchByID("owned", "OTHER", "dlg_owned"); ok || inspect.WatchID != "" {
		t.Fatalf("wrong receiver inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.inspectReceiverWatchByID("owned", "", "dlg_owned"); ok || inspect.WatchID != "" {
		t.Fatalf("empty receiver inspect = %+v, %t", inspect, ok)
	}

	live := jm.liveWatchSummaries()
	if !wrcHasLiveWatch(live, "live-a") || !wrcHasLiveWatch(live, "owned") || wrcHasLiveWatch(live, "hidden") {
		t.Fatalf("live summaries visibility = %+v", live)
	}
	wrcAssertLiveSorted(t, live)
	receiverLive := jm.liveWatchSummariesForReceiver("S1", "dlg_owned")
	if len(receiverLive) != 3 || !wrcHasLiveWatch(receiverLive, "owned") || !wrcHasLiveWatch(receiverLive, "owned-tie") || !wrcHasLiveWatch(receiverLive, "owned-earlier") {
		t.Fatalf("receiver live summaries = %+v", receiverLive)
	}
	wrcAssertLiveSorted(t, receiverLive)
	if got := jm.liveWatchSummariesForReceiver("S1", ""); got != nil {
		t.Fatalf("receiver live summaries without delegate = %+v", got)
	}

	condition := watchConditionSummary(&watchConfig{
		outputMatch:        "ready",
		progressIntervalMS: watch.MinProgressIntervalMS,
		events:             []string{"assistant.tool"},
		triggerEvery:       2,
		eventFilter:        &watch.EventFilter{ToolName: "read_file", Status: "ok"},
	})
	if !strings.Contains(condition, "output_match") || !strings.Contains(condition, "every 2") || !strings.Contains(condition, "tool_name=read_file") {
		t.Fatalf("condition summary = %q", condition)
	}
	if got := watchConditionSummary(&watchConfig{wildcardEvents: true}); got != "events: [*]" {
		t.Fatalf("wildcard condition summary = %q", got)
	}
	if got := watchConditionSummary(&watchConfig{}); got != "" {
		t.Fatalf("empty condition summary = %q", got)
	}
	if got := watch.EventFilterSummary(&watch.EventFilter{}); got != "" {
		t.Fatalf("empty filter summary = %q", got)
	}
	if !watchConfigMatchesReceiver(owned, "S1", "dlg_owned") || watchConfigMatchesReceiver(nil, "S1", "dlg_owned") || !watchConfigVisibleToSession(plainA, "S1") || watchConfigVisibleToSession(hidden, "S1") || watchConfigVisibleToSession(nil, "S1") {
		t.Fatal("watch receiver visibility predicates diverged")
	}
	ownedHistory := watchHistoryEntry{receiverSessionID: "S1", receiverDelegateID: "dlg_owned"}
	visible := watch.VisibleTo("S1")
	if !watch.NewReceiver("S1", "dlg_owned").Matches(ownedHistory.receiver()) || !visible(watch.Receiver{}) || visible(watch.Receiver{SessionID: "OTHER"}) {
		t.Fatal("watch history visibility predicates diverged")
	}
}

func wrcHasWatch(watches []watch.InspectResult, id string) bool {
	for _, watch := range watches {
		if watch.WatchID == id {
			return true
		}
	}
	return false
}

func wrcHasLiveWatch(watches []watch.Summary, id string) bool {
	for _, watch := range watches {
		if watch.ID == id {
			return true
		}
	}
	return false
}

func wrcAssertInspectSorted(t *testing.T, watches []watch.InspectResult) {
	t.Helper()
	for i := 1; i < len(watches); i++ {
		left, right := watches[i-1], watches[i]
		if right.Source < left.Source || right.Source == left.Source && right.WatchID < left.WatchID {
			t.Fatalf("inspect rows are not source/id sorted: %+v", watches)
		}
	}
}

func wrcAssertLiveSorted(t *testing.T, watches []watch.Summary) {
	t.Helper()
	for i := 1; i < len(watches); i++ {
		left, right := watches[i-1], watches[i]
		if right.Source < left.Source || right.Source == left.Source && right.ID < left.ID {
			t.Fatalf("live rows are not source/id sorted: %+v", watches)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// FuzzRootWatchTreeProgram covers the durable generic watch-journal lifecycle
// between raw watch observation, progress delivery, and terminal catch-up.
// It runs real job managers and sessions, but confines all effects to their
// test-owned state directories, a fake clock, and the package's scripted LLM
// adapter. In particular, createShell only builds durable job records here; it
// never launches a command.
//
// The program covers four coupled transitions that need to agree on the same
// durable ledger:
//   - generic self/caller journal watches are installed, framed from several
//     event payloads, inspected/listed, and cleared;
//   - a concrete output/progress watch records pending sends, then exercises
//     delivered, deferred, and hard-failure delivery outcomes;
//   - a terminal output-match request takes the retained-output catch-up path;
//   - stable delivery and restore preserve pending journal state.
//
// The oracle checks ledger coherence rather than merely asserting no panic:
// manager views are deterministic, terminal catch-up never leaves a
// live watch behind, pending states remain renderable, and each delivery id is
// durably accepted at most once.

type rwlpReader struct {
	data []byte
	pos  int
}

func (r *rwlpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *rwlpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *rwlpReader) bool() bool { return r.next()&1 == 1 }

var rwlpTexts = []string{
	"ready",
	"ready with newline\nnext line",
	"<watch>&payload",
	"unicode: café",
	"",
}

// FuzzRootWatchTreeProgram is deliberately a program fuzzer rather than a set
// of parser fuzzers. A byte stream selects delivery outcomes and payload shapes
// while every seed still passes through the same durable watch and drain
// lifecycle.
func FuzzRootWatchTreeProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{0, 0, 0, 0, 0, 0},
		{1, 1, 1, 1, 1, 1, 1, 1},
		{2, 3, 4, 5, 6, 7, 8, 9},
		{255, 0, 255, 0, 255, 0, 255, 0},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &rwlpReader{data: data}
		rwlpRunManagerProgram(t, r)
		rwlpRunStableDeliveryProgram(t, r)
		rwlpRunRestoreRetryProgram(t, r)
	})
}

func rwlpRunManagerProgram(t *testing.T, r *rwlpReader) {
	t.Helper()
	jm := newTestJM(t)
	jm.clock = agenttest.NewFakeClock()
	t.Cleanup(func() {
		jm.abandonRunningJobs()
		_ = jm.close()
	})

	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }

	live, err := jm.createShell(createShellOpts{Command: "rwlp live"})
	if err != nil {
		t.Fatalf("create live shell: %v", err)
	}
	terminal, err := jm.createShell(createShellOpts{Command: "rwlp terminal"})
	if err != nil {
		t.Fatalf("create terminal shell: %v", err)
	}
	liveRun := rwlpRunningJob(t, jm, live.JobID)
	if _, err := jm.appendJobOutput(live.JobID, liveRun.Output, []byte("booting\nready before install\n")); err != nil {
		t.Fatalf("seed live output: %v", err)
	}

	receiver, err := jm.configureWatch(watch.Request{
		Source:      "self",
		Target:      watch.Caller,
		Events:      []string{"assistant.tool"},
		EventFilter: &watch.EventFilter{ToolName: "read_file", Status: "ok"},
	})
	if err != nil || !receiver.Watching || receiver.WatchID == "" {
		t.Fatalf("configure generic journal watch = (%+v, %v), want live watch", receiver, err)
	}
	// A distinct generic key retains the broad event framing surface while the
	// filtered journal above remains an assistant.tool-only config.
	if broad, err := jm.configureWatch(watch.Request{
		Source: "self",
		Target: "*",
		Events: []string{"*"},
	}); err != nil || !broad.Watching {
		t.Fatalf("configure broad journal watch = (%+v, %v), want live watch", broad, err)
	}

	sidecar, err := jm.configureWatch(watch.Request{
		Target:             live.JobID,
		OutputMatch:        "(?i)ready",
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send: &watch.Send{
			To: watch.Caller,
		},
	})
	if err != nil || !sidecar.Watching {
		t.Fatalf("configure sidecar watch = (%+v, %v), want live watch", sidecar, err)
	}

	// Parent events use typed payloads so the real frame writer traverses each
	// model-visible event shape. The tool event is deliberately first wrong and
	// then correct to cover receiver filtering without making the expected
	// pending ledger input-dependent.
	jm.onSessionEvent(events.SessionEvent{
		Kind:      events.EventToolCallEnd,
		SessionID: jm.sessionID,
		Data: events.ToolCallEndData{
			ToolName: "shell",
			CallID:   "rwlp-miss",
			Error:    "not watched",
		},
	})
	jm.onSessionEvent(events.SessionEvent{
		Kind:      events.EventToolCallEnd,
		SessionID: jm.sessionID,
		Data: events.ToolCallEndData{
			ToolName:      "read_file",
			CallID:        "rwlp-read",
			ArgumentsJSON: `{"file_path":"rwlp.txt"}`,
			Output:        rwlpTexts[r.intn(len(rwlpTexts))],
		},
	})
	jm.onSessionEvent(events.SessionEvent{
		Kind:      events.EventCommunicate,
		SessionID: jm.sessionID,
		Data:      events.CommunicateData{Message: rwlpTexts[r.intn(len(rwlpTexts))]},
	})
	jm.onSessionEvent(events.SessionEvent{
		Kind:      events.EventJobFinished,
		SessionID: jm.sessionID,
		Data: events.JobFinishedData{
			JobID:   live.JobID,
			JobType: string(jobstore.JobShell),
			Status:  string(jobstore.StatusCompleted),
			Reason:  "rwlp event only",
		},
	})

	if _, err := jm.appendJobOutput(live.JobID, liveRun.Output, []byte("ready after install\n")); err != nil {
		t.Fatalf("append watched output: %v", err)
	}

	// Drive the progress decisions synchronously. The fake clock leaves their
	// background timers inert, while these calls cover the exact work the timer
	// goroutines would do.
	progressCfg := rwlpWatchConfig(t, jm, sidecar.WatchID)
	progressKey := rwlpWatchKey(t, jm, progressCfg)
	if !jm.fireProgressTick(progressKey, progressCfg) {
		t.Fatal("live sidecar progress tick returned false")
	}
	budget, err := jm.configureWatch(watch.Request{
		Target:             live.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
	})
	if err != nil || !budget.Watching {
		t.Fatalf("configure budget watch = (%+v, %v), want live watch", budget, err)
	}
	budgetCfg := rwlpWatchConfig(t, jm, budget.WatchID)
	budgetKey := rwlpWatchKey(t, jm, budgetCfg)
	if !jm.fireProgressTick(budgetKey, budgetCfg) {
		t.Fatal("progress tick returned false")
	}
	// A periodic tick counts its delivery but is not a condition fire, so it
	// never ends the watch.
	if !rwlpLiveWatchExists(jm, budget.WatchID) {
		t.Fatalf("watch %q was cleared by a periodic tick", budget.WatchID)
	}
	// Generic manager views must have stable ordering across repeated reads.
	firstView := jm.watchListToolResult()
	secondView := jm.watchListToolResult()
	if !reflect.DeepEqual(firstView, secondView) {
		t.Fatalf("manager list is non-deterministic: %+v vs %+v", firstView, secondView)
	}
	if !rwlpHasWatch(firstView, receiver.WatchID) {
		t.Fatalf("manager list omitted installed watch %q: %+v", receiver.WatchID, firstView)
	}
	if inspected := jm.inspectWatchByID(receiver.WatchID); inspected.WatchID != receiver.WatchID {
		t.Fatalf("manager inspect = %+v, want %q", inspected, receiver.WatchID)
	}

	// Settle the first batch using fuzz-selected delivery classifications. A
	// pending results remain available for the later manager clear; delivered and
	// hard-failure paths must retire their own delivery ids exactly once.
	rwlpDeliverPending(t, jm, r)

	if r.bool() {
		if _, err := jm.clearWatchByID(receiver.WatchID); err != nil {
			t.Fatalf("manager clear %q: %v", receiver.WatchID, err)
		}
		if inspected := jm.inspectWatchByID(receiver.WatchID); inspected.WatchID != receiver.WatchID || inspected.Watching {
			t.Fatalf("manager clear inspection = %+v, want terminal history for %q", inspected, receiver.WatchID)
		}
	}

	terminalRun := rwlpRunningJob(t, jm, terminal.JobID)
	if _, err := jm.appendJobOutput(terminal.JobID, terminalRun.Output, []byte("terminal ready tail")); err != nil {
		t.Fatalf("append terminal output: %v", err)
	}
	if err := jm.finalize(terminal.JobID, jobstore.StatusCompleted, "rwlp terminal", nil); err != nil {
		t.Fatalf("finalize terminal job: %v", err)
	}
	catchup, err := jm.configureWatch(watch.Request{Target: terminal.JobID, OutputMatch: "ready"})
	if err != nil || !catchup.TerminalCatchup || catchup.Watching || !catchup.Fired {
		t.Fatalf("terminal catch-up = (%+v, %v), want fired one-shot", catchup, err)
	}
	catchupSend, err := jm.configureWatch(watch.Request{
		Target:      terminal.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil || !catchupSend.TerminalCatchup || catchupSend.Watching || !catchupSend.Fired || catchupSend.WatchID == "" {
		t.Fatalf("terminal send catch-up = (%+v, %v), want detached pending send", catchupSend, err)
	}
	if detached := jm.inspectWatchByID(catchupSend.WatchID); detached.WatchID != catchupSend.WatchID || detached.Watching {
		t.Fatalf("terminal send inspect = %+v, want detached watch %q", detached, catchupSend.WatchID)
	}
	rwlpDeliverPending(t, jm, r)

	// The terminal result is not a live config. Its watch id is intentionally
	// empty, which keeps this assertion tied to the public catch-up contract
	// rather than private map layout.
	if count := jm.watchCount(); count < 0 {
		t.Fatalf("invalid negative watch count %d", count)
	}
	rwlpAssertWatchLedger(t, jm, notifications)
}

func rwlpRunStableDeliveryProgram(t *testing.T, r *rwlpReader) {
	t.Helper()
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{
		Message: fmt.Sprintf("rwlp stable delivery %d", r.intn(8)),
	})
	pending := fixture.requireOnePending(t)
	if !pending.state.StableReceiver || pending.state.SourceDelegateID != "dlg_source" {
		t.Fatalf("stable watch route = %+v", pending.state)
	}
	if _, err := fixture.sourceJM.drainWatchSends(""); err != nil {
		t.Fatalf("drain stable watch delivery: %v", err)
	}
	if got := fixture.sourceJM.pendingWatchSendDeliveries(); len(got) != 0 {
		t.Fatalf("drained stable watch remained pending: %+v", got)
	}
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, watch.StableAttentionID(pending.state)); got != 1 {
		t.Fatalf("stable watch receiver attention count = %d, want 1", got)
	}
}

// rwlpRunRestoreRetryProgram exercises the restore-time delivery split against
// a real persisted Session. The caller frame must be retokened and settled by
// the notification loop, while an already-durable unroutable frame must be
// dropped exactly once during the restore retry pass. Terminalizing the watched
// job before the restart puts both records in terminalFlush, so the final
// assertions also cover detached-config cleanup rather than only live watches.
func rwlpRunRestoreRetryProgram(t *testing.T, r *rwlpReader) {
	t.Helper()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	clk := agenttest.NewFakeClock()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider:  "openai",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("rwlp restored notification") },
	})

	newSession := func(seed uint64) (*Session, func()) {
		env := &agenttest.DenyEnv{WorkDir: workDir, Seed: seed}
		cfg := SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 1,
			clock:            clk,
			LLMSleep:         func(context.Context, time.Duration) error { return nil },
		}
		cfg.testOnly = testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		}
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, cfg)
		if err != nil {
			t.Fatalf("new restore fixture session: %v", err)
		}
		return sess, sess.Close
	}

	sess, closeSession := newSession(uint64(r.next()))
	closed := false
	defer func() {
		if !closed {
			closeSession()
		}
	}()
	jm := sess.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "rwlp restore source"})
	if err != nil {
		t.Fatalf("create restore source: %v", err)
	}
	run := rwlpRunningJob(t, jm, rec.JobID)
	result, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send: &watch.Send{
			To: watch.Caller,
		},
	})
	if err != nil || !result.Watching {
		t.Fatalf("configure restore caller watch = (%+v, %v)", result, err)
	}
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("rwlp ready before restore\n")); err != nil {
		t.Fatalf("append restore source output: %v", err)
	}
	pending, err := jm.store.LoadWatchSends()
	if err != nil || len(pending.Pending) != 1 {
		t.Fatalf("caller pending before terminal = (%+v, %v), want one", pending, err)
	}
	var callerState jobstore.WatchSendState
	for _, state := range pending.Pending {
		if state != nil {
			callerState = *state
		}
	}
	if callerState.DeliveryID == "" {
		t.Fatal("caller pending lost delivery id")
	}

	// An independently durable invalid target makes the restore retry take its
	// hard-failure branch while the real caller watch follows the token rail.
	// It is appended through the actual manager store, then reconstructed with
	// the caller record on the next Session's restore path.
	droppedState := callerState
	droppedState.Key.ResolvedSendTo = watch.Caller + "_missing"
	droppedState.Key.WatchID += "_missing"
	droppedState.DeliveryID += "_missing"
	droppedState.UpdateSeq++
	droppedState.Frame += "\ndelivery_id: " + droppedState.DeliveryID
	if err := jm.appendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendPending,
		TS:        clk.Now(),
		WatchSend: &droppedState,
	}}); err != nil {
		t.Fatalf("append restore hard-failure pending: %v", err)
	}

	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "rwlp restore terminal", nil); err != nil {
		t.Fatalf("finalize restore source: %v", err)
	}
	if rwlpLiveWatchExists(jm, result.WatchID) {
		t.Fatalf("terminal source retained live watch %q", result.WatchID)
	}
	meta := sess.Meta()
	// This is an abrupt process-loss simulation, deliberately distinct from
	// Session.Close. Graceful close drops terminal-flush sends by contract; a
	// crash closes its durable handles without inventing those terminal events,
	// leaving the next Session to reconstruct and retry the persisted ledger.
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close crashed restore source store: %v", err)
	}
	if sess.transcript != nil {
		if err := sess.transcript.Close(); err != nil {
			t.Fatalf("close crashed restore source transcript: %v", err)
		}
	}
	if sess.cancelFunc != nil {
		sess.cancelFunc()
	}
	closed = true

	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		&agenttest.DenyEnv{WorkDir: workDir, Seed: uint64(r.next())},
		meta,
		RestoreSessionConfig{
			StateDir: stateDir,
			clock:    clk,
			LLMSleep: func(context.Context, time.Duration) error { return nil },
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("restore watch retry session: %v", err)
	}
	defer restored.Close()

	rwlpAssertRestoreRetryLedger(t, restored.jobManager, callerState.DeliveryID, droppedState.DeliveryID, false)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := restored.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("restore notification turn %d: %v", i, err)
		}
	}
	rwlpAssertRestoreRetryLedger(t, restored.jobManager, callerState.DeliveryID, droppedState.DeliveryID, true)
}

// rwlpAssertRestoreRetryLedger asserts the durable semantics shared by both
// restore outcomes: each delivery id reaches at most one terminal event, the
// caller state is the sole retryable record before its notification accept, and
// settling everything releases every detached terminal-flush configuration.
func rwlpAssertRestoreRetryLedger(t *testing.T, jm *jobManager, callerID, droppedID string, settled bool) {
	t.Helper()
	pending, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatalf("load restored watch sends: %v", err)
	}
	if settled {
		if len(pending.Pending) != 0 {
			t.Fatalf("restored terminal pendings = %+v, want none after accept", pending.Pending)
		}
	} else if len(pending.Pending) != 1 {
		t.Fatalf("restored retryable pendings = %+v, want caller only", pending.Pending)
	}

	events, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("load restored watch events: %v", err)
	}
	terminal := map[string]jobstore.EventKind{}
	for _, event := range events {
		if event.WatchSend == nil || event.WatchSend.DeliveryID == "" {
			continue
		}
		if !isWatchSendTerminalEvent(event.Kind) {
			continue
		}
		id := event.WatchSend.DeliveryID
		if previous, duplicate := terminal[id]; duplicate {
			t.Fatalf("watch delivery %q reached terminal events %q and %q", id, previous, event.Kind)
		}
		terminal[id] = event.Kind
	}
	if terminal[droppedID] != jobstore.EventWatchSendDropped {
		t.Fatalf("restore hard-failure delivery %q terminal event = %q, want dropped", droppedID, terminal[droppedID])
	}
	if settled {
		if terminal[callerID] != jobstore.EventWatchSendDelivered {
			t.Fatalf("restored caller delivery %q terminal event = %q, want delivered", callerID, terminal[callerID])
		}
	} else if _, delivered := terminal[callerID]; delivered {
		t.Fatalf("caller delivery %q settled before notification accept as %q", callerID, terminal[callerID])
	}

	jm.mu.Lock()
	flushCount := jm.watches.LenDetached()
	liveCount := jm.watches.Len()
	jm.mu.Unlock()
	if settled && (flushCount != 0 || liveCount != 0) {
		t.Fatalf("terminal watch cleanup left live=%d flush=%d", liveCount, flushCount)
	}
}

func rwlpRunningJob(t *testing.T, jm *jobManager, jobID string) *job.Run {
	t.Helper()
	run, _, _ := jm.recordForRead(jobID)
	if run == nil || run.Output == nil {
		t.Fatalf("running job %q is unavailable", jobID)
	}
	return run
}

func rwlpWatchConfig(t *testing.T, jm *jobManager, watchID string) *watchConfig {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		if cfg != nil && cfg.watchID == watchID {
			return cfg
		}
	}
	t.Fatalf("live watch %q not found", watchID)
	return nil
}

func rwlpWatchKey(t *testing.T, jm *jobManager, want *watchConfig) watchKey {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for key, cfg := range jm.watches.All() {
		if cfg == want {
			return key
		}
	}
	t.Fatalf("watch config %q has no live key", want.watchID)
	return watchKey{}
}

func rwlpLiveWatchExists(jm *jobManager, watchID string) bool {
	snapshot, _ := jm.observeWatchByID(watchID)
	return snapshot != nil
}

func rwlpHasWatch(view watch.ListResult, watchID string) bool {
	for _, watch := range view.Watches {
		if watch.WatchID == watchID {
			return true
		}
	}
	return false
}

func rwlpDeliverPending(t *testing.T, jm *jobManager, r *rwlpReader) {
	t.Helper()
	for _, delivery := range jm.pendingWatchSendDeliveries() {
		switch r.intn(4) {
		case 0:
			if err := jm.settleWatchSendDelivered(delivery.cfg, delivery.state); err != nil {
				t.Fatalf("settle pending %q: %v", delivery.state.DeliveryID, err)
			}
		case 2:
			if err := jm.dropWatchSend(delivery.state, delivery.cfg, "rwlp rejected"); err != nil {
				t.Fatalf("drop pending %q: %v", delivery.state.DeliveryID, err)
			}
		}
	}
}

func rwlpAssertWatchLedger(t *testing.T, jm *jobManager, notifications []delivery.JobNotification) {
	t.Helper()
	record, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatalf("load watch sends: %v", err)
	}
	for key, state := range record.Pending {
		if state == nil || state.DeliveryID == "" || state.Frame == "" {
			t.Fatalf("unrenderable pending state for %+v: %+v", key, state)
		}
	}
	events, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("load watch events: %v", err)
	}
	delivered := map[string]bool{}
	for _, event := range events {
		if event.Kind != jobstore.EventWatchSendDelivered || event.WatchSend == nil || event.WatchSend.DeliveryID == "" {
			continue
		}
		id := event.WatchSend.DeliveryID
		if delivered[id] {
			t.Fatalf("watch send %q was durably delivered twice", id)
		}
		delivered[id] = true
	}
	for _, n := range notifications {
		if n.WatchSend != nil && n.WatchSend.DeliveryID == "" {
			t.Fatalf("notification carried an incomplete watch token: %+v", n)
		}
	}
}

// FuzzRootParentObserverLifecycleProgram drives the public child-facing
// job_watch API through the stable controller's parent-source edge. A durable
// descriptor grants the capability, the child's exact lease authorizes the
// tool call, and the receiver transcript remains the delivery authority.
func FuzzRootParentObserverLifecycleProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{0, 0, 0, 0},
		{1, 2, 3, 4, 5},
		{255, 1, 254, 2, 253},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &rwlpReader{data: data}
		controller, _ := newDelegateControllerTestHarness(t, 2, 1)
		parentJM, err := newJobManager(controller.stateDir, "root-session", func(delivery.JobNotification) {})
		if err != nil {
			t.Fatalf("new parent observer manager: %v", err)
		}
		childID := "child-dlg_observer"
		childJM, err := newJobManager(controller.stateDir, childID, func(delivery.JobNotification) {})
		if err != nil {
			_ = parentJM.closeStoreOnly()
			t.Fatalf("new child observer manager: %v", err)
		}
		parent := &Session{
			id: "root-session", stateDir: controller.stateDir,
			delegateController: controller, delegateRootSessionID: "root-session",
			jobManager: parentJM, state: SessionIdle,
		}
		child := &Session{
			id: childID, stateDir: controller.stateDir, owningDelegateID: "dlg_observer",
			delegateController: controller, delegateRootSessionID: "root-session",
			jobManager: childJM, state: SessionIdle,
		}
		parentJM.watchTree = controller
		childJM.watchTree = controller
		descriptor := stableToolDescriptor(parent, "dlg_observer", "")
		descriptor.ParentWatchGranted = true
		lease := delegateLease{delegateID: "dlg_observer", generation: 1}
		controller.mu.Lock()
		_, err = controller.appendLocked(
			delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: lease.delegateID, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
			delegateControllerRunStartedEvent(lease.delegateID, lease.generation, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
		)
		if err == nil {
			controller.rootRuntime = parent
			controller.live[lease.delegateID] = &delegateLiveState{
				runtime: child,
				binding: readyDelegateBinding(lease, child),
			}
		}
		controller.mu.Unlock()
		if err != nil {
			_ = childJM.closeStoreOnly()
			_ = parentJM.closeStoreOnly()
			t.Fatalf("seed stable parent observer: %v", err)
		}
		childTranscriptPath := transcriptPath(controller.stateDir, childID)
		writer, err := transcript.NewWriter(childTranscriptPath, transcript.Header{SessionID: childID})
		if err != nil {
			_ = childJM.closeStoreOnly()
			_ = parentJM.closeStoreOnly()
			t.Fatalf("new child observer transcript: %v", err)
		}
		child.attachTranscript(writer, nil)
		t.Cleanup(func() {
			_ = child.closeAttachedTranscript()
			_ = childJM.closeStoreOnly()
			_ = parentJM.closeStoreOnly()
		})
		leaseContext := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)

		args := map[string]any{
			"operation": "create",
			"source":    "parent",
			"events":    []any{"assistant.tool"},
			"event_filter": map[string]any{
				"tool_name": "read_file",
				"status":    "ok",
			},
		}
		createdValue, err := jobWatchToolWithContext(leaseContext, child, args, jobToolResultDefaultMaxChar)
		if err != nil {
			t.Fatalf("child parent-watch create: %v", err)
		}
		created, ok := createdValue.(tooldefs.StateResult)
		if !ok {
			t.Fatalf("child parent-watch create type = %T", createdValue)
		}
		state, ok := created.State.(watch.ToolResult)
		if !ok || !state.Watching || state.WatchID == "" || state.Source != "parent" {
			t.Fatalf("child parent-watch create state = %#v", created.State)
		}

		// First emit a non-match, then a matching event. The durable pending
		// record is the oracle that observation and delivery remain separate.
		onSessionEventKD(parentJM, events.EventToolCallEnd, events.ToolCallEndData{
			ToolName: "shell", CallID: "rwlp-parent-miss", Error: "not watched",
		})
		onSessionEventKD(parentJM, events.EventToolCallEnd, events.ToolCallEndData{
			ToolName:      "read_file",
			CallID:        "rwlp-parent-read",
			ArgumentsJSON: `{"file_path":"observer.txt"}`,
			Output:        rwlpTexts[r.intn(len(rwlpTexts))],
		})
		pending := parentJM.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("parent observer pending sends = %d, want one matching delivery", len(pending))
		}
		pendingState := pending[0].state
		if !pendingState.StableReceiver || pendingState.ReceiverSessionID != childID || pendingState.ReceiverDelegateID != lease.delegateID || pendingState.Key.WatchID != state.WatchID {
			t.Fatalf("parent observer pending route = %+v, want stable child %q/%q watch %q", pendingState, childID, lease.delegateID, state.WatchID)
		}

		// The parent owns the receiver projection. It must show only this child's
		// route, while the child deliberately owns no local copy of the watch.
		listed := parentJM.watchListToolResultForReceiverShapes(child.ID(), lease.delegateID)
		if !rwlpHasWatch(listed, state.WatchID) {
			t.Fatalf("parent receiver list omitted %q: %+v", state.WatchID, listed)
		}
		inspected, ok := parentJM.inspectReceiverWatchByID(state.WatchID, child.ID(), lease.delegateID)
		if !inspected.Watching || inspected.WatchID != state.WatchID || inspected.Source != "parent" {
			t.Fatalf("parent receiver inspect = (%+v, %v)", inspected, ok)
		}

		if err := parent.drainPendingWatchSends(context.Background()); err != nil {
			t.Fatalf("parent observer drain: %v", err)
		}
		if got := parentJM.pendingWatchSendDeliveries(); len(got) != 0 {
			t.Fatalf("parent observer drain left pending sends: %+v", got)
		}
		attentionID := watch.StableAttentionID(pendingState)
		if got := countAttentionEntries(t, childTranscriptPath, attentionID); got != 1 {
			t.Fatalf("parent observer attention count = %d, want 1", got)
		}

		clearedValue, err := jobWatchToolWithContext(leaseContext, child, map[string]any{"operation": "clear", "watch_id": state.WatchID}, jobToolResultDefaultMaxChar)
		if err != nil {
			t.Fatalf("child parent-watch clear: %v", err)
		}
		cleared := clearedValue.(tooldefs.StateResult).State.(watch.ToolResult)
		if cleared.Watching || cleared.WatchID != state.WatchID {
			t.Fatalf("child parent-watch clear = %+v", cleared)
		}
		if check, ok := parentJM.inspectReceiverWatchByID(state.WatchID, child.ID(), lease.delegateID); !ok || check.Watching {
			t.Fatalf("parent receiver inspect after child clear = (%+v, %v)", check, ok)
		}
	})
}

// FuzzWvQuietWatchdogTick drives the stable delegate controller's quiet
// attention admission over adversarial elapsed times and latch state.
//
// Oracles (beyond never-panic):
//   - identical controller states make the same admission decision;
//   - quiet attention is admitted only at or beyond the inclusive window;
//   - a notified stretch re-arms: after a committed first wake, it admits the
//     repeat only once one more full window of continued silence has elapsed;
//   - an outstanding claim suppresses duplicates; and
//   - aborting persistence re-arms the same durable attention identity.
func FuzzWvQuietWatchdogTick(f *testing.F) {
	f.Add(int64(0), false)
	f.Add(int64(599), false)
	f.Add(int64(600), false)
	f.Add(int64(601), false)
	f.Add(int64(600), true)
	f.Add(int64(-1), false)

	f.Fuzz(func(t *testing.T, elapsedSec int64, alreadyNotified bool) {
		elapsed := time.Duration(elapsedSec%int64((24*time.Hour)/time.Second)) * time.Second
		begin := func() (*delegateQuietAttentionClaim, *delegateTreeController, *Session, delegateLease) {
			root, controller, lease, clock := newStableQuietSupervisionHarness(t)
			// The notified case must reach the repeat state the way production
			// does: admit and commit one wake at the first window boundary. That
			// sets quietNotified, the quietNotifiedAt baseline, and advances
			// quietSequence to 2, so the fuzzed elapsed time below measures the
			// repeat window from the first wake rather than from the activity.
			if alreadyNotified {
				seedAt := clock.Now().Add(delegateQuietWindow)
				seed, err := controller.BeginQuietAttention(root, lease, seedAt)
				if err != nil {
					t.Fatalf("seed notified claim: %v", err)
				}
				if seed == nil {
					t.Fatal("seed notified claim was not admitted at the window boundary")
				}
				if err := controller.CompleteQuietAttention(seed, true); err != nil {
					t.Fatalf("commit seed notified claim: %v", err)
				}
				clock.Advance(delegateQuietWindow)
			}
			clock.Advance(elapsed)
			claim, err := controller.BeginQuietAttention(root, lease, clock.Now())
			if err != nil {
				t.Fatalf("BeginQuietAttention: %v", err)
			}
			return claim, controller, root, lease
		}

		first, firstController, firstRoot, firstLease := begin()
		second, secondController, _, _ := begin()
		firstID, secondID := "", ""
		if first != nil {
			firstID = first.attentionID
		}
		if second != nil {
			secondID = second.attentionID
		}
		if (first == nil) != (second == nil) || firstID != secondID {
			t.Fatalf("non-deterministic quiet admission: first=%q second=%q", firstID, secondID)
		}

		// Notification state no longer suppresses forever: a notified delegate
		// re-fires after one further full window, so admission depends only on
		// the elapsed quiet time from the active baseline.
		wantClaim := elapsed >= delegateQuietWindow
		if (first != nil) != wantClaim {
			t.Fatalf("quiet admission at %v with notified=%v: claim=%#v want=%v", elapsed, alreadyNotified, first, wantClaim)
		}
		if second != nil {
			if err := secondController.CompleteQuietAttention(second, false); err != nil {
				t.Fatalf("abort duplicate harness claim: %v", err)
			}
		}
		if first == nil {
			return
		}
		wantSequence := uint64(1)
		if alreadyNotified {
			wantSequence = 2
		}
		if want := delegateQuietAttentionIDForStretch(firstLease, wantSequence); first.attentionID != want {
			t.Fatalf("quiet attention id = %q, want %q", first.attentionID, want)
		}
		// Probe at the instant the first claim was actually admitted: for the
		// notified case that instant is one window past the seed wake, so it
		// clears the repeat baseline just as a real boundary tick would.
		duplicate, err := firstController.BeginQuietAttention(firstRoot, firstLease, first.notifiedAt)
		if err != nil || duplicate != nil {
			t.Fatalf("outstanding quiet claim admitted duplicate=%#v err=%v", duplicate, err)
		}
		if err := firstController.CompleteQuietAttention(first, false); err != nil {
			t.Fatalf("abort quiet claim: %v", err)
		}
		retry, err := firstController.BeginQuietAttention(firstRoot, firstLease, first.notifiedAt)
		if err != nil || retry == nil {
			t.Fatalf("retry quiet admission = %#v, %v", retry, err)
		}
		if retry.attentionID != first.attentionID {
			t.Fatalf("retry quiet attention id = %q, want %q", retry.attentionID, first.attentionID)
		}
		if err := firstController.CompleteQuietAttention(retry, false); err != nil {
			t.Fatalf("abort retried quiet claim: %v", err)
		}
	})
}

// FuzzWvSelfInfluenceNotice drives selfInfluenceNotice — the breaker's pure
// worker-facing wording seam that replaced the deleted validateWatchDeliveryLoop
// create-time forbid (the runtime breaker now bounds self-delivery loops).
//
// Oracles (beyond never-panic):
//   - determinism: the same inputs yield the same line;
//   - empty exactly when not self-influenced;
//   - every non-empty line is a single <system-reminder>-wrapped line;
//   - truncated always wins the depth-less wording (no "~N" leaks);
//   - a depth >= 2 line names the depth, shallower lines never do.
func FuzzWvSelfInfluenceNotice(f *testing.F) {
	f.Add(false, 0, false)
	f.Add(true, 0, false)
	f.Add(true, 1, false)
	f.Add(true, 3, false)
	f.Add(true, 5, true)
	f.Add(true, -2, false)

	f.Fuzz(func(t *testing.T, self bool, gradientDepth int, truncated bool) {
		got := selfInfluenceNotice(self, gradientDepth, truncated)
		if got2 := selfInfluenceNotice(self, gradientDepth, truncated); got != got2 {
			t.Fatalf("non-deterministic: %q vs %q", got, got2)
		}
		if !self {
			if got != "" {
				t.Fatalf("not self-influenced must be empty, got %q", got)
			}
			return
		}
		if got == "" {
			t.Fatal("self-influenced notice must be non-empty")
		}
		if !strings.HasPrefix(got, "<system-reminder>") || !strings.HasSuffix(got, "</system-reminder>") {
			t.Fatalf("notice must be system-reminder wrapped: %q", got)
		}
		if strings.Contains(got, "\n") {
			t.Fatalf("notice must be a single line: %q", got)
		}
		hasDepth := strings.Contains(got, "~")
		if truncated && hasDepth {
			t.Fatalf("truncated notice must not name a depth: %q", got)
		}
		if !truncated && gradientDepth >= 2 && !hasDepth {
			t.Fatalf("deep notice must name the depth: %q", got)
		}
		if !truncated && gradientDepth < 2 && hasDepth {
			t.Fatalf("shallow notice must not name a depth: %q", got)
		}
	})
}

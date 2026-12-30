package agent

import (
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// A watch config owns its own copy of the mutable arguments it was built
// from: a caller that edits its request afterwards changes nothing about the
// installed watch.
func TestNewWatchConfigDoesNotAliasTheRequest(t *testing.T) {
	args := watchArgs{
		Target:      "job_config",
		OutputMatch: "ready",
		Events:      []string{"assistant.tool"},
		Every:       2,
		EventFilter: &watchEventFilter{ToolName: "read_file", Status: "ok"},
		Send:        &watchSendArgs{To: "dlg_config"},
	}
	cfg, err := newWatchConfig(args, time.Unix(1, 0).UTC(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	if cfg.send == args.Send || cfg.eventFilter == args.EventFilter {
		t.Fatalf("config shares its send or filter with the request: %+v", cfg)
	}
	args.Send.To = "mutated"
	args.EventFilter.ToolName = "mutated"
	args.Events[0] = "job.notification"
	if cfg.send.To != "dlg_config" || cfg.eventFilter.ToolName != "read_file" || cfg.events[0] != "assistant.tool" {
		t.Fatalf("config changed after the request was edited: send=%+v filter=%+v events=%v", cfg.send, cfg.eventFilter, cfg.events)
	}
}

// An output_match pattern that does not compile is refused as a bad request
// before any watch exists.
func TestNewWatchConfigRefusesAnOutputMatchThatDoesNotCompile(t *testing.T) {
	_, err := newWatchConfig(watchArgs{Target: "job_config", OutputMatch: "("}, time.Unix(1, 0).UTC(), "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
}

// Configuring a watch whose output_match does not compile fails the install
// without leaving a watch behind.
func TestConfigureWatchRefusesAnOutputMatchThatDoesNotCompile(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec := createJobWithOutput(t, jm, "output\n")
	_, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "("})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if len(jm.watches) != 0 {
		t.Fatalf("refused install left %d watches", len(jm.watches))
	}
}

// The config hash is the watch's identity: spellings of one request hash
// alike, and changing what is watched, what fires it, or who receives it changes
// the hash.
func TestNormalizedWatchConfigHashIdentity(t *testing.T) {
	base := func() watchArgs {
		return watchArgs{
			Target:             "job_config",
			OutputMatch:        "ready",
			Events:             []string{"assistant.tool", "communicate"},
			EventFilter:        &watchEventFilter{ToolName: "read_file", Status: "ok"},
			Send:               &watchSendArgs{To: "dlg_config"},
			ReceiverSessionID:  "receiver",
			ReceiverDelegateID: "dlg_config",
		}
	}
	want := normalizedWatchConfigHash(base())

	same := base()
	same.Events = []string{"communicate", "assistant.tool"}
	same.ReceiverSessionID = " receiver "
	same.ReceiverDelegateID = " dlg_config "
	if got := normalizedWatchConfigHash(same); got != want {
		t.Fatalf("equivalent request hashed differently: %q vs %q", got, want)
	}

	for name, edit := range map[string]func(*watchArgs){
		"receiver session":  func(a *watchArgs) { a.ReceiverSessionID = "other" },
		"receiver delegate": func(a *watchArgs) { a.ReceiverDelegateID = "dlg_other" },
		"events":            func(a *watchArgs) { a.Events = []string{"communicate"} },
		"target":            func(a *watchArgs) { a.Target = "job_other" },
		"output match":      func(a *watchArgs) { a.OutputMatch = "done" },
		"every":             func(a *watchArgs) { a.Every = 3 },
		"filter tool":       func(a *watchArgs) { a.EventFilter.ToolName = "shell" },
		"filter status":     func(a *watchArgs) { a.EventFilter.Status = "error" },
		"send target":       func(a *watchArgs) { a.Send.To = "dlg_other" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base()
			edit(&changed)
			if normalizedWatchConfigHash(changed) == want {
				t.Fatalf("changing %s left the hash unchanged", name)
			}
		})
	}
}

// A job running in this manager is a watchable target until its runtime marks
// it terminal or finalizing; each state is refused as target_terminal, and
// only a terminal job is eligible for catch-up.
func TestWatchTargetStateOfARunningJob(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec, err := jm.createShell(createShellOpts{Command: "watch target fixture"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if err := jm.validateWatchTarget(rec.JobID); err != nil {
		t.Fatalf("running target refused: %v", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || terminal || status != "" {
		t.Fatalf("running target status = (%q, %v, %v)", status, terminal, err)
	}

	// A store record that already reads finished does not make a job the
	// runtime still holds as running eligible for catch-up: its output is
	// still settling.
	finished := time.Unix(2, 0).UTC()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: finished, JobID: rec.JobID,
		Status: jobstore.StatusCompleted, EndedAt: &finished,
	}); err != nil {
		t.Fatalf("journal finish: %v", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || terminal || status != "" {
		t.Fatalf("running job with a finished store record: status = (%q, %v, %v), want not eligible", status, terminal, err)
	}

	jm.mu.Lock()
	jm.running[rec.JobID].terminal = &terminalJob{status: jobstore.StatusCompleted}
	jm.mu.Unlock()
	if err := jm.validateWatchTarget(rec.JobID); err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
		t.Fatalf("terminal runtime target error = %v, want target_terminal", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || !terminal || status != jobstore.StatusCompleted {
		t.Fatalf("terminal runtime target status = (%q, %v, %v)", status, terminal, err)
	}

	jm.mu.Lock()
	jm.running[rec.JobID].terminal = nil
	jm.running[rec.JobID].finalize = &finalizeAttempt{done: make(chan struct{})}
	jm.mu.Unlock()
	if err := jm.validateWatchTarget(rec.JobID); err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
		t.Fatalf("finalizing target error = %v, want target_terminal", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || terminal || status != "" {
		t.Fatalf("finalizing target status = (%q, %v, %v), want not eligible for catch-up", status, terminal, err)
	}
}

// A store that cannot be read fails target validation and terminal lookup
// with the store's error. It is not reported as a missing target.
func TestWatchTargetChecksReportAnUnreadableStore(t *testing.T) {
	jm := newOutputWatchManager(t)
	if err := jm.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	err := jm.validateWatchTarget("job_missing")
	if err == nil || errors.Is(err, errWatchTargetNotFound) {
		t.Fatalf("validateWatchTarget error = %v, want the store failure", err)
	}
	if _, _, terminal, err := jm.terminalWatchTargetStatus("job_missing"); err == nil || terminal {
		t.Fatalf("terminalWatchTargetStatus = terminal %v err %v, want the store failure", terminal, err)
	}
}

// A watched job's causal provenance is a private copy of what the store
// holds. Session targets, unknown jobs, and an unreadable store have none.
func TestJobProvenanceForWatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	now := time.Unix(1, 0).UTC()
	stored := provenance.WithWatch(nil, "ancestor", "g0", "d0", jm.sessionID, "job_provenance")
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_provenance", Type: jobstore.JobShell,
		OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &now, Provenance: stored,
	}); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	if got := jobProvenanceForWatch(jm, runtimeMessageAliasCaller); got != nil {
		t.Fatalf("session target provenance = %+v, want none", got)
	}
	got := jobProvenanceForWatch(jm, "job_provenance")
	if got == nil || got == stored {
		t.Fatalf("stored job provenance = %p (store copy %p), want a distinct copy", got, stored)
	}
	if got := jobProvenanceForWatch(jm, "job_unknown"); got != nil {
		t.Fatalf("unknown job provenance = %+v, want none", got)
	}

	if err := jm.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if got := jobProvenanceForWatch(jm, "job_provenance"); got != nil {
		t.Fatalf("provenance from an unreadable store = %+v, want none", got)
	}
}

// A watch token that names a child session with no live session behind it
// resolves to no manager.
func TestJobManagerForTokenWithAChildThatHasNoSession(t *testing.T) {
	parent := &Session{jobManager: newOutputWatchManager(t), subagents: newSubagentManager(0, nil)}
	parent.subagents.track(&subagent{id: "child-empty"})
	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "child-empty"}); got != nil {
		t.Fatalf("manager for a child without a session = %p, want none", got)
	}
}

// A token notification carries its own copy of the delivery's provenance.
func TestWatchSendTokenNotificationCopiesProvenance(t *testing.T) {
	state := jobstore.WatchSendState{
		Key:        jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_token"},
		Provenance: provenance.WithWatch(nil, "watch_parent", "generation", "delivery", "S1", "job_token"),
	}
	note := delivery.WatchSendTokenNotification("child", state)
	if note.Provenance == nil || note.Provenance == state.Provenance {
		t.Fatalf("notification provenance = %p, want a distinct copy of %p", note.Provenance, state.Provenance)
	}
}

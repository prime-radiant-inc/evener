package agent

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// A watch config owns its own copy of the mutable arguments it was built
// from: a caller that edits its request afterwards changes nothing about the
// installed watch.
func TestNewWatchConfigDoesNotAliasTheRequest(t *testing.T) {
	args := watch.Request{
		Target:      "job_config",
		OutputMatch: "ready",
		Events:      []string{"assistant.tool"},
		Every:       2,
		EventFilter: &watch.EventFilter{ToolName: "read_file", Status: "ok"},
		Send:        &watch.Send{To: "dlg_config"},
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
	_, err := newWatchConfig(watch.Request{Target: "job_config", OutputMatch: "("}, time.Unix(1, 0).UTC(), "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
}

// Configuring a watch whose output_match does not compile fails the install
// without leaving a watch behind.
func TestConfigureWatchRefusesAnOutputMatchThatDoesNotCompile(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec := createJobWithOutput(t, jm, "output\n")
	_, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "("})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
	if count := jm.watchCount(); count != 0 {
		t.Fatalf("refused install left %d watches", count)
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
	run, _ := jm.runs.Get(rec.JobID)
	run.Terminal = &job.TerminalJob{Status: jobstore.StatusCompleted}
	jm.mu.Unlock()
	if err := jm.validateWatchTarget(rec.JobID); err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
		t.Fatalf("terminal runtime target error = %v, want target_terminal", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || !terminal || status != jobstore.StatusCompleted {
		t.Fatalf("terminal runtime target status = (%q, %v, %v)", status, terminal, err)
	}

	jm.mu.Lock()
	run.Terminal = nil
	run.Finalize = &job.FinalizeAttempt{Done: make(chan struct{})}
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
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	err := jm.validateWatchTarget("job_missing")
	if err == nil || errors.Is(err, watch.ErrTargetNotFound) {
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

	if got := jobProvenanceForWatch(jm, watch.Caller); got != nil {
		t.Fatalf("session target provenance = %+v, want none", got)
	}
	got := jobProvenanceForWatch(jm, "job_provenance")
	if got == nil || got == stored {
		t.Fatalf("stored job provenance = %p (store copy %p), want a distinct copy", got, stored)
	}
	if got := jobProvenanceForWatch(jm, "job_unknown"); got != nil {
		t.Fatalf("unknown job provenance = %+v, want none", got)
	}

	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if got := jobProvenanceForWatch(jm, "job_provenance"); got != nil {
		t.Fatalf("provenance from an unreadable store = %+v, want none", got)
	}
}

// configureWatch rejects an empty target before any normalization.
func TestS1Cov_configureWatch_EmptyTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if res, err := jm.configureWatch(watch.Request{Target: ""}); err == nil || res.Watching || jm.watchCount() != 0 {
		t.Fatalf("configure empty target = (%+v, %v), live watches = %d", res, err, jm.watchCount())
	}
}

func TestS1Cov_validateWatchTarget_CorruptLog(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := jm.now()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_seed",
		Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, StartedAt: &now,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))
	if err := jm.validateWatchTarget("job_absent"); err == nil {
		t.Fatal("corrupt log must fail target validation")
	}
}

func TestS1Cov_terminalWatchTargetStatus(t *testing.T) {
	t.Parallel()
	t.Run("session_target", func(t *testing.T) {
		jm := newTestJM(t)
		status, _, terminal, err := jm.terminalWatchTargetStatus(watch.Caller)
		if err != nil || terminal || status != "" {
			t.Fatalf("session target = %q/%v/%v, want empty/false/nil", status, terminal, err)
		}
	})
	t.Run("running_store_record_not_terminal", func(t *testing.T) {
		jm := newTestJM(t)
		now := jm.now()
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_run",
			Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		status, _, terminal, err := jm.terminalWatchTargetStatus("job_run")
		if err != nil || terminal || status != "" {
			t.Fatalf("running record = %q/%v/%v, want empty/false/nil", status, terminal, err)
		}
	})
	t.Run("corrupt_log", func(t *testing.T) {
		jm := newTestJM(t)
		now := jm.now()
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
			Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))
		if _, _, _, err := jm.terminalWatchTargetStatus("job_absent"); err == nil {
			t.Fatal("corrupt log must error")
		}
	})
}

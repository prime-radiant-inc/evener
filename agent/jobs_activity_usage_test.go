package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestLoadHistoricalActivityBaseReadsUsage pins that a retained session's own
// token totals come from its transcript's per-turn usage blocks, not from the
// session meta: the activity tree renders a delegate's spend even when the
// session closed before it persisted a cumulative total.
func TestLoadHistoricalActivityBaseReadsUsage(t *testing.T) {
	t.Parallel()
	sessionID := "histusagechild"
	stateDir := seedHistoricalActivityUsage(t, sessionID, "Usage child", time.Unix(400, 0).UTC(), true,
		llm.Usage{InputTokens: 1200, OutputTokens: 300, TotalTokens: 1500})

	loaded, err := loadHistoricalActivityBase(stateDir, sessionID, true, newHistoricalActivityCache(context.Background(), ""))
	if err != nil {
		t.Fatalf("loadHistoricalActivityBase: %v", err)
	}
	if loaded.snapshot.Usage == nil {
		t.Fatal("snapshot.Usage is nil, want totals from the transcript")
	}
	if loaded.snapshot.Usage.InputTokens != 1200 || loaded.snapshot.Usage.OutputTokens != 300 || loaded.snapshot.Usage.TotalTokens != 1500 {
		t.Errorf("Usage = %+v, want 1200/300/1500", loaded.snapshot.Usage)
	}
}

// TestLoadHistoricalActivityBaseReadsUsageWithoutJobsFile covers the early
// no-jobs.jsonl return: usage must be filled there too, since a retained
// session that never ran a job still spent tokens.
func TestLoadHistoricalActivityBaseReadsUsageWithoutJobsFile(t *testing.T) {
	t.Parallel()
	sessionID := "histusagenojobs"
	stateDir := seedHistoricalActivityUsage(t, sessionID, "No jobs", time.Unix(410, 0).UTC(), false,
		llm.Usage{InputTokens: 42, OutputTokens: 7, TotalTokens: 49})

	loaded, err := loadHistoricalActivityBase(stateDir, sessionID, false, newHistoricalActivityCache(context.Background(), ""))
	if err != nil {
		t.Fatalf("loadHistoricalActivityBase: %v", err)
	}
	if loaded.snapshot.Usage == nil {
		t.Fatal("snapshot.Usage is nil on the no-jobs-file path, want totals from the transcript")
	}
	if loaded.snapshot.Usage.InputTokens != 42 || loaded.snapshot.Usage.OutputTokens != 7 {
		t.Errorf("Usage = %+v, want 42/7", loaded.snapshot.Usage)
	}
}

// TestLoadHistoricalActivityBaseUsageNilWithoutTokenData pins the nil-not-zero
// contract: a transcript with no usage blocks leaves snapshot.Usage nil so the
// wire omits the field and the UI hides the token cluster instead of rendering
// ↑0 ↓0.
func TestLoadHistoricalActivityBaseUsageNilWithoutTokenData(t *testing.T) {
	t.Parallel()
	sessionID := "histusagenone"
	stateDir := seedHistoricalActivityUsage(t, sessionID, "No usage", time.Unix(420, 0).UTC(), true, llm.Usage{})

	loaded, err := loadHistoricalActivityBase(stateDir, sessionID, true, newHistoricalActivityCache(context.Background(), ""))
	if err != nil {
		t.Fatalf("loadHistoricalActivityBase: %v", err)
	}
	if loaded.snapshot.Usage != nil {
		t.Errorf("snapshot.Usage = %+v, want nil for a transcript with no token data", loaded.snapshot.Usage)
	}
}

// TestLoadHistoricalActivityBaseRejectsUnsafeSessionID is a kata 1gc4 sibling
// site: sessionID here can arrive as a descendant ID pulled out of a
// persisted job record (buildActivityContinuationAt), not only as an
// already-indexed root, so it must be refused before either the meta load or
// the jobs.jsonl path join below it — both of which happen unconditionally,
// the second one even when the meta load itself fails.
func TestLoadHistoricalActivityBaseRejectsUnsafeSessionID(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	_, err := loadHistoricalActivityBase(stateDir, "../escaped", true, newHistoricalActivityCache(context.Background(), ""))
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("loadHistoricalActivityBase(%q) error = %v, want schema.ErrInvalidSessionID", "../escaped", err)
	}
}

func TestActivityUsageFromCumulative(t *testing.T) {
	t.Parallel()
	if got := activityUsageFromCumulative(nil); got != nil {
		t.Fatalf("nil usage = %+v, want nil", got)
	}
	zero := schema.CumulativeUsage{}
	if got := activityUsageFromCumulative(&zero); got != nil {
		t.Fatalf("zero usage = %+v, want nil", got)
	}
	usage := &schema.CumulativeUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 20, TotalTokens: 170}
	got := activityUsageFromCumulative(usage)
	if got == nil || got.InputTokens != 100 || got.OutputTokens != 50 || got.CacheReadTokens != 20 || got.TotalTokens != 170 {
		t.Fatalf("usage = %+v, want %+v", got, usage)
	}
	if &got.InputTokens == &usage.InputTokens {
		t.Fatal("returned pointer aliases input struct")
	}
}

func TestProjectStableActivityDelegateCopiesChildUsage(t *testing.T) {
	t.Parallel()
	want := &appwire.EvenerUsage{InputTokens: 41200, OutputTokens: 6100}
	child := &activitySessionSnapshot{SessionID: "child", Ref: "local:child", Usage: want}
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "inspect")},
		Children:  map[string]*activitySessionSnapshot{"child": child},
	}
	delegate := projectStableActivityDelegate(snap, snap.Delegates["dlg_1"], newActivityBudget(), 0, nil, 0)
	if delegate.Usage == nil || *delegate.Usage != *want || delegate.Usage == want {
		t.Fatalf("delegate usage=%+v want copy of %+v", delegate.Usage, want)
	}
}

// seedHistoricalActivityUsage creates a retained session with its transcript
// usage, optionally backed by a jobs journal so the loader takes its main
// path rather than the no-jobs-file early return.
func seedHistoricalActivityUsage(t *testing.T, sessionID, name string, createdAt time.Time, withJob bool, usage llm.Usage) string {
	t.Helper()
	stateDir := t.TempDir()
	savePastActivityMeta(t, stateDir, sessionID, name)
	if withJob {
		writeOneHistoricalJob(t, stateDir, sessionID)
	}
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{
		ID: sessionID, Model: "gpt-5.2", CreatedAt: createdAt,
	}, transcriptTurnWithUsage(usage))
	return stateDir
}

// writeOneHistoricalJob persists one completed shell job so the loader takes
// its main jobs.jsonl path rather than the no-jobs-file early return.
func writeOneHistoricalJob(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	started := time.Unix(401, 0).UTC()
	ended := started.Add(time.Second)
	s1cov_writeJobLog(t, stateDir, sessionID,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_hist_shell", Type: jobstore.JobShell, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &started, Description: "historical shell"},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job_hist_shell", Status: jobstore.StatusCompleted, EndedAt: &ended},
	)
}

// appendTurnWithUsage appends one assistant turn carrying the given usage,
// mirroring the writer idiom from transcript_views_test.go.
func transcriptTurnWithUsage(usage llm.Usage) schema.Turn {
	return schema.Turn{
		Kind:      schema.TurnAssistant,
		Message:   llm.Assistant("done"),
		Timestamp: time.Unix(402, 0).UTC(),
		Usage:     usage,
	}
}

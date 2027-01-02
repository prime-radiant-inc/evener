package delegatetree

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

func TestChildrenIndexAndSubtreeWalk(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"root_a": nil,
		"a":      {DelegateID: "a", Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
		"b":      {DelegateID: "b", Descriptor: delegatestore.Descriptor{ParentDelegateID: "a"}},
		"c":      {DelegateID: "c", Descriptor: delegatestore.Descriptor{ParentDelegateID: "b"}},
		"d":      {DelegateID: "d", Descriptor: delegatestore.Descriptor{ParentDelegateID: "a"}},
	}
	idx := DeriveChildrenIndex(state)
	idx = AddChildEdge(idx, "e", "d")
	// Add a cycle edge to prove WalkSubtree terminates.
	idx = AddChildEdge(idx, "a", "c")

	members := SubtreeMembers(idx, "a")
	for _, want := range []string{"a", "b", "c", "d", "e"} {
		if _, ok := members[want]; !ok {
			t.Fatalf("missing member %q in %v", want, members)
		}
	}
	if len(members) != 5 {
		t.Fatalf("unexpected member count: %d (%v)", len(members), members)
	}

	var visited []string
	WalkSubtree(idx, "a", func(_, childID string) bool {
		visited = append(visited, childID)
		return childID != "b"
	})
	if slices.Contains(visited, "c") {
		t.Fatalf("expected pruning at b to skip c, got %v", visited)
	}
}

func TestValidateShellWorkCommit(t *testing.T) {
	t.Parallel()
	noop := func() {}
	cases := map[string]struct {
		present     bool
		tokenMatch  bool
		committed   bool
		jobID       string
		cancel      context.CancelFunc
		closing     bool
		stopCovered bool
		wantCancel  bool
		wantErr     error
	}{
		"ok":                {present: true, tokenMatch: true, jobID: "job-1", cancel: noop},
		"closing cancels":   {present: true, tokenMatch: true, jobID: "job-1", cancel: noop, closing: true, wantCancel: true},
		"stop cancels":      {present: true, tokenMatch: true, jobID: "job-1", cancel: noop, stopCovered: true, wantCancel: true},
		"missing work":      {tokenMatch: true, jobID: "job-1", cancel: noop, wantErr: ErrStaleLease},
		"wrong token":       {present: true, jobID: "job-1", cancel: noop, wantErr: ErrStaleLease},
		"already committed": {present: true, tokenMatch: true, committed: true, jobID: "job-1", cancel: noop, wantErr: ErrStaleLease},
		"empty job id":      {present: true, tokenMatch: true, cancel: noop, wantErr: ErrStaleLease},
		"nil cancel":        {present: true, tokenMatch: true, jobID: "job-1", wantErr: ErrStaleLease},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gotCancel, err := ValidateShellWorkCommit(tc.present, tc.tokenMatch, tc.committed, tc.jobID, tc.cancel, tc.closing, tc.stopCovered)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if gotCancel != tc.wantCancel {
				t.Fatalf("cancelNow = %v, want %v", gotCancel, tc.wantCancel)
			}
		})
	}
}

func TestAdvertiseArtifactsDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	if AdvertiseArtifactsDir("") != "" {
		t.Fatal("empty dir should stay empty")
	}
	if AdvertiseArtifactsDir(filepath.Join(dir, "missing")) != "" {
		t.Fatal("missing dir should be empty")
	}
	if AdvertiseArtifactsDir(file) != "" {
		t.Fatal("regular file should be rejected")
	}
	if AdvertiseArtifactsDir(link) != "" {
		t.Fatal("symlink should be rejected")
	}
	if AdvertiseArtifactsDir(sub) != sub {
		t.Fatal("real dir should be advertised")
	}
}

func TestIntentsAndPackets(t *testing.T) {
	t.Parallel()
	now := func() time.Time { return time.Unix(100, 0).UTC() }
	lease := Lease{DelegateID: "dlg_1", Generation: 2}

	if ResolveStalePolicy(FinishStaleSuppress, ErrStaleLease) != nil {
		t.Fatal("suppress should clear stale error")
	}
	if ResolveStalePolicy(FinishStaleSwallow, ErrStaleLease) != nil {
		t.Fatal("swallow should clear stale error")
	}
	if !errors.Is(ResolveStalePolicy(FinishStalePropagate, ErrStaleLease), ErrStaleLease) {
		t.Fatal("propagate should keep stale error")
	}
	if !errors.Is(ResolveStalePolicy(FinishStaleSuppress, ErrTargetBusy), ErrTargetBusy) {
		t.Fatal("non-stale error must pass through")
	}

	b, err := SupervisionDecision(delegatestore.PhaseRunning, true, true, true, SettlementOrdinary)
	if err != nil || b != SupervisionContinue {
		t.Fatalf("got (%v, %v), want (Continue, nil)", b, err)
	}
	b, err = SupervisionDecision(delegatestore.PhaseRunning, true, true, true, SettlementTerminal)
	if err != nil || b != SupervisionProceed {
		t.Fatalf("got (%v, %v), want (Proceed, nil)", b, err)
	}
	b, err = SupervisionDecision(delegatestore.PhaseIdle, true, true, false, SettlementOrdinary)
	if !errors.Is(err, ErrTargetBusy) || b != SupervisionSuppress {
		t.Fatalf("got (%v, %v), want (Suppress, TargetBusy)", b, err)
	}

	// StoppedRunPacket restamps reported packets while keeping evidence and survives JSON null metadata.
	reported := delegatestore.TerminalPacket{
		Kind:     delegatestore.PacketReported,
		Message:  json.RawMessage(`"done"`),
		Metadata: json.RawMessage(`{"scratch_path":"/tmp/s","outcome":"completed"}`),
	}
	stopped := StoppedRunPacket(reported)
	if stopped.Kind != delegatestore.PacketTerminalError || string(stopped.Message) != `"done"` {
		t.Fatalf("unexpected stopped packet: %+v", stopped)
	}
	var meta TerminalPacketMetadata
	if err := json.Unmarshal(stopped.Metadata, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Outcome != delegatestore.OutcomeStopped || meta.Reason != delegatestore.ReasonStoppedByParent || meta.ScratchPath != "/tmp/s" {
		t.Fatalf("unexpected stopped metadata: %+v", meta)
	}
	nullMeta := StoppedRunPacket(delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: json.RawMessage(`null`)})
	if err := json.Unmarshal(nullMeta.Metadata, &meta); err != nil || meta.Outcome != delegatestore.OutcomeStopped {
		t.Fatalf("null metadata failed: err=%v meta=%+v", err, meta)
	}

	// Settling without prepared terminal errors cleanly.
	bad := BuildGenerationFinishBatch(lease, &delegatestore.Aggregate{Phase: delegatestore.PhaseSettling}, Finish{}, now)
	if bad.Err == nil {
		t.Fatal("expected error when settling without prepared terminal")
	}

	// Stopping attaches atomic hold event.
	stopBatch := BuildGenerationFinishBatch(lease, &delegatestore.Aggregate{Phase: delegatestore.PhaseStopping}, Finish{HoldAttentionID: "att-1"}, now)
	if stopBatch.Err != nil || !stopBatch.Stopped || len(stopBatch.Events) != 2 || stopBatch.Events[1].AttentionHeld == nil {
		t.Fatalf("unexpected stopping batch: %+v", stopBatch)
	}

	// Running completion with no packet falls back to missing_terminal.
	missBatch := BuildGenerationFinishBatch(lease, &delegatestore.Aggregate{Phase: delegatestore.PhaseRunning}, Finish{Outcome: delegatestore.OutcomeCompleted}, now)
	if missBatch.Err != nil || len(missBatch.Events) != 2 || missBatch.Events[1].RunFinished.Outcome.Status != delegatestore.OutcomeFailed || missBatch.Events[1].RunFinished.Outcome.Reason != "missing_terminal" {
		t.Fatalf("unexpected missing-packet batch: %+v", missBatch)
	}

	// Non-resumable turn exhaustion sets closure and emits resumability closed.
	resumable := false
	exMeta, _ := json.Marshal(TerminalPacketMetadata{
		Outcome:             delegatestore.OutcomeExhausted,
		ExhaustionBudget:    delegatestore.ExhaustionBudgetTurns,
		ExhaustionLimit:     3,
		ExhaustionResumable: &resumable,
	})
	exPacket := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: exMeta}
	exBatch := BuildGenerationFinishBatch(lease, &delegatestore.Aggregate{Phase: delegatestore.PhaseSettling, PreparedTerminal: &exPacket}, Finish{}, now)
	if exBatch.Err != nil || !exBatch.Closure || len(exBatch.Events) != 2 || exBatch.Events[1].ResumabilityClosed == nil {
		t.Fatalf("unexpected exhaustion batch: %+v", exBatch)
	}
}

func TestShellEvidenceMemoAndRepair(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(50, 0).UTC()
	if err := store.Append(jobstore.Event{
		Kind:       jobstore.EventJobStarted,
		TS:         now,
		JobID:      "job-run",
		Type:       jobstore.JobShell,
		OutputPath: filepath.Join(dir, "jobs", "job-run.log"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(jobstore.Event{
		Kind:  jobstore.EventJobStarted,
		TS:    now,
		JobID: "job-term",
		Type:  jobstore.JobShell,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          now,
		JobID:       "job-term",
		Status:      jobstore.StatusCompleted,
		TerminalGen: "tg-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(jobstore.Event{
		Kind:    jobstore.EventWatchRegistered,
		TS:      now,
		WatchID: "w-1",
		Watch: &jobstore.WatchEvent{
			Target:           "job-term",
			SendTo:           "caller",
			Generation:       "wg-1",
			OwnerSessionID:   "sess-1",
			VisibleSessionID: "sess-1",
			ConfigHash:       "cfg-1",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var memo ShellEvidenceMemo
	ev, err := memo.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ev.RunningJobIDs, []string{"job-run"}) {
		t.Fatalf("running = %v", ev.RunningJobIDs)
	}
	if len(ev.UnnotifiedTerminal) != 1 || ev.UnnotifiedTerminal[0].JobID != "job-term" {
		t.Fatalf("unnotified = %+v", ev.UnnotifiedTerminal)
	}
	if !slices.Equal(ev.TerminalWatchJobIDs, []string{"job-term"}) {
		t.Fatalf("terminal watches = %v", ev.TerminalWatchJobIDs)
	}

	// Second read hits cache; repair finishes running job, arms unnotified, and clears/announces watch.
	if _, err := memo.Read(path); err != nil {
		t.Fatal(err)
	}
	if err := ExecuteShellRepair(ShellRepairPlan{
		DelegateID:          "dlg_1",
		StorePath:           path,
		RunningJobIDs:       ev.RunningJobIDs,
		TerminalWatchJobIDs: ev.TerminalWatchJobIDs,
		UnnotifiedTerminal:  ev.UnnotifiedTerminal,
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	after, err := memo.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.RunningJobIDs) != 0 || len(after.TerminalWatchJobIDs) != 0 || len(after.UnnotifiedTerminal) != 0 {
		t.Fatalf("expected repaired evidence clear, got %+v", after)
	}
}

func TestSavedDelegateMeta(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "sess-root"
	childID := "sess-child"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: rootID}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(schema.SessionTranscriptPath(stateDir, childID), transcript.Header{
		SessionID:       childID,
		ParentSessionID: rootID,
		CreatedAt:       time.Unix(10, 0).UTC(),
		Model:           "m-hdr",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	cache := delegatestore.NewFoldCache(4)
	// No journal yet: refused as unproven.
	if _, err := SavedDelegateMeta(context.Background(), stateDir, childID, cache, delegatestore.ScanEventsFrom); err == nil {
		t.Fatal("expected error when delegate journal is missing")
	}

	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(stateDir, rootID))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Append(nil, delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: "dlg_1",
		Created: &delegatestore.DelegateCreated{
			Descriptor: delegatestore.Descriptor{
				OwnerSessionID:  rootID,
				ChildSessionID:  childID,
				TranscriptRef:   "sessions/" + childID + "/transcript.jsonl",
				AgentType:       "general",
				ToolNameCeiling: []string{"communicate"},
				Name:            "worker",
				Task:            "do work",
				ResolvedModel:   "m-desc",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	meta, err := SavedDelegateMeta(context.Background(), stateDir, childID, cache, delegatestore.ScanEventsFrom)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ID != childID || meta.ParentSessionID != rootID || meta.JobTreeRootSessionID != rootID || meta.Name != "worker" || meta.Model != "m-hdr" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Self-loop in transcript headers is rejected.
	_, err = SavedDelegateRoot(context.Background(), stateDir, transcript.Header{SessionID: "sess-x", ParentSessionID: "sess-x"})
	if err == nil {
		t.Fatal("expected cycle error")
	}
}

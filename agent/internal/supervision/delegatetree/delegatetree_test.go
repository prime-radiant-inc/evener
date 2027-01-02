package delegatetree

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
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

func TestStableShellNotificationExcerpt(t *testing.T) {
	t.Parallel()
	t.Run("output bytes mismatch returns empty", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		outputPath := filepath.Join(dir, "output.log")
		if err := os.WriteFile(outputPath, []byte("hello world"), 0o644); err != nil {
			t.Fatalf("write output: %v", err)
		}
		rec := &jobstore.JobRecord{
			JobID:       "j1",
			Status:      jobstore.StatusCompleted,
			Type:        jobstore.JobShell,
			OutputPath:  outputPath,
			OutputBytes: 999,
		}
		if got := StableShellNotificationExcerpt("/some/store/jobs.jsonl", rec, delivery.TranscriptReaderAbsent); got.Text != "" {
			t.Fatalf("expected empty excerpt for bytes mismatch, got %#v", got)
		}
	})

	t.Run("default path derived from storePath", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		jDir := filepath.Join(dir, "jobs")
		if err := os.MkdirAll(jDir, 0o755); err != nil {
			t.Fatalf("mkdir jobs: %v", err)
		}
		content := "some output\n"
		if err := os.WriteFile(filepath.Join(jDir, "job-shell.log"), []byte(content), 0o644); err != nil {
			t.Fatalf("write output: %v", err)
		}
		rec := &jobstore.JobRecord{
			JobID:       "job-shell",
			Status:      jobstore.StatusCompleted,
			Type:        jobstore.JobShell,
			OutputBytes: int64(len(content)),
		}
		if got := StableShellNotificationExcerpt(filepath.Join(dir, "jobs.jsonl"), rec, delivery.TranscriptReaderAbsent); got.Text == "" {
			t.Fatalf("expected non-empty excerpt from default path, got %#v", got)
		}
	})
}

func TestStableShellAttentionContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := "completed output\n"
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
	}
	desc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"read_transcript"},
	}
	if got := StableShellAttentionContent("/store/jobs.jsonl", desc, rec); got == "" {
		t.Fatal("expected non-empty content")
	}

	largeContent := "HEAD_MARKER_" + string(make([]byte, 8000)) + "_TAIL_MARKER"
	largePath := filepath.Join(dir, "large.log")
	if err := os.WriteFile(largePath, []byte(largeContent), 0o644); err != nil {
		t.Fatalf("write large output: %v", err)
	}
	largeRec := &jobstore.JobRecord{
		JobID:       "j2",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  largePath,
		OutputBytes: int64(len(largeContent)),
	}
	largeGot := StableShellAttentionContent("/store/jobs.jsonl", desc, largeRec)
	if !strings.Contains(largeGot, "HEAD_MARKER_") || !strings.Contains(largeGot, "_TAIL_MARKER") {
		t.Fatalf("expected head and tail markers in large stable shell attention, got %q", largeGot)
	}
	if !strings.Contains(largeGot, `read_transcript(transcript_ref="job:j2", offset_bytes=2048)`) {
		t.Fatalf("expected offset_bytes=2048 continuation in large stable shell attention, got %q", largeGot)
	}

	codeDesc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"read_transcript", "run_code"},
		Config:          schema.ConfigSnapshot{CodeMode: true, ToolMode: toolcatalog.ModeCodeModeOnly},
	}
	codeGot := StableShellAttentionContent("/store/jobs.jsonl", codeDesc, largeRec)
	if !strings.Contains(codeGot, "tools.read_transcript") {
		t.Fatalf("a code_mode_only delegate's stable shell attention must route through run_code's bridge: %q", codeGot)
	}
	if strings.Contains(codeGot, "inspect with read_transcript(") {
		t.Fatalf("the repair must not teach a direct call a code_mode_only delegate rejects: %q", codeGot)
	}
}

func TestStableShellAttentionContent_FailedJobCarriesSearchCue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "failed.log")
	out, err := jobstore.OpenOutput(outputPath, job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	content := "HEAD_MARKER_" + strings.Repeat("h", 4000) +
		strings.Repeat("filler line\n", 200) +
		"--- FAIL: TestWidget\n    widget_test.go:42: want 3, got 4\n" +
		strings.Repeat("m", 10000) + "\n" +
		strings.Repeat("t", 4000) + "_TAIL_MARKER"
	if _, err := out.Append([]byte(content)); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}
	exit := 1
	rec := &jobstore.JobRecord{
		JobID:       "jfail",
		Status:      jobstore.StatusCommandExitedNonzero,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
		ExitCode:    &exit,
	}
	desc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"read_transcript"},
	}
	got := StableShellAttentionContent(filepath.Join(dir, "store.jsonl"), desc, rec)
	for _, want := range []string{`search failures with read_transcript(transcript_ref="job:jfail"`, "HEAD_MARKER_"} {
		if !strings.Contains(got, want) {
			t.Errorf("replayed failed-job notice missing %q, got %q", want, got)
		}
	}
}

func TestExecuteShellRepair_InvalidStorePaths(t *testing.T) {
	t.Parallel()
	now := time.Unix(20, 0).UTC()
	for name, path := range map[string]string{
		"empty":       "",
		"nonexistent": filepath.Join(t.TempDir(), "missing", "jobs.jsonl"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := ExecuteShellRepair(ShellRepairPlan{DelegateID: "dlg_1", StorePath: path}, now); err == nil {
				t.Fatalf("expected error for %s store path", name)
			}
		})
	}
}

func TestFilterRepairableShellEvidence(t *testing.T) {
	t.Parallel()
	ev := ShellRuntimeLossEvidence{
		RunningJobIDs:       []string{"live", "dead"},
		PendingNotification: []ShellNotificationIdentity{{JobID: "live", TerminalGeneration: "g1"}, {JobID: "dead", TerminalGeneration: "g2"}},
		TerminalWatchJobIDs: []string{"live", "dead"},
		UnnotifiedTerminal:  []ShellNotificationIdentity{{JobID: "live", TerminalGeneration: "g3"}, {JobID: "dead", TerminalGeneration: "g4"}},
	}
	if unchanged := FilterRepairableShellEvidence(ev, nil); !reflect.DeepEqual(unchanged, ev) {
		t.Fatalf("nil liveJobIDs modified evidence: %#v", unchanged)
	}
	got := FilterRepairableShellEvidence(ev, map[string]struct{}{"live": {}})
	want := ShellRuntimeLossEvidence{
		RunningJobIDs:       []string{"dead"},
		PendingNotification: []ShellNotificationIdentity{{JobID: "dead", TerminalGeneration: "g2"}},
		TerminalWatchJobIDs: []string{"dead"},
		UnnotifiedTerminal:  []ShellNotificationIdentity{{JobID: "dead", TerminalGeneration: "g4"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filtered = %#v, want %#v", got, want)
	}
}

func TestReconcileEvidenceMatchesState(t *testing.T) {
	t.Parallel()
	a := &delegatestore.Aggregate{}
	b := &delegatestore.Aggregate{}
	for _, tc := range []struct {
		name      string
		state     delegatestore.State
		shells    map[string]ShellRuntimeLossEvidence
		attention map[string][]string
		want      bool
	}{
		{"empty", delegatestore.State{}, nil, nil, true},
		{"matching", delegatestore.State{"a": a, "b": b}, map[string]ShellRuntimeLossEvidence{"a": {}, "b": {}}, map[string][]string{"a": nil, "b": nil}, true},
		{"shell count mismatch", delegatestore.State{"a": a}, map[string]ShellRuntimeLossEvidence{"a": {}, "b": {}}, map[string][]string{"a": nil}, false},
		{"attention count mismatch", delegatestore.State{"a": a}, map[string]ShellRuntimeLossEvidence{"a": {}}, map[string][]string{"a": nil, "b": nil}, false},
		{"nil aggregate", delegatestore.State{"a": nil}, map[string]ShellRuntimeLossEvidence{"a": {}}, map[string][]string{"a": nil}, false},
		{"missing shell", delegatestore.State{"a": a, "b": b}, map[string]ShellRuntimeLossEvidence{"a": {}}, map[string][]string{"a": nil, "b": nil}, false},
		{"missing attention", delegatestore.State{"a": a, "b": b}, map[string]ShellRuntimeLossEvidence{"a": {}, "b": {}}, map[string][]string{"a": nil}, false},
	} {
		if got := ReconcileEvidenceMatchesState(ReconcileEvidence{Shells: tc.shells, Attention: tc.attention}, tc.state); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	scoped := ReconcileEvidence{
		StopRequestSeq: 7,
		Shells:         map[string]ShellRuntimeLossEvidence{"a": {}, "b": {}},
		Attention:      map[string][]string{"b": nil},
	}
	members := map[string]struct{}{"b": {}}
	if !StopReconcileEvidenceMatchesState(scoped, delegatestore.State{"a": a, "b": b}, 7, members) {
		t.Fatal("expected scoped evidence to match active stop")
	}
	if StopReconcileEvidenceMatchesState(scoped, delegatestore.State{"a": a, "b": b}, 8, members) {
		t.Fatal("expected mismatched stop sequence to fail")
	}
	if StopReconcileEvidenceMatchesState(scoped, delegatestore.State{"a": a, "b": b}, 7, nil) {
		t.Fatal("expected nil stop members to fail")
	}
	if StopReconcileEvidenceMatchesState(scoped, delegatestore.State{"a": a, "b": nil}, 7, members) {
		t.Fatal("expected nil member aggregate to fail")
	}
}

func TestLeafFirstAndStopAdmission(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"root":  {DelegateID: "root", CurrentRunOpen: false},
		"mid_b": {DelegateID: "mid_b", Descriptor: delegatestore.Descriptor{ParentDelegateID: "root"}},
		"mid_a": {DelegateID: "mid_a", Descriptor: delegatestore.Descriptor{ParentDelegateID: "root"}, CurrentRunOpen: true},
		"leaf":  {DelegateID: "leaf", Descriptor: delegatestore.Descriptor{ParentDelegateID: "mid_a"}},
	}
	if got := Depth(state, "leaf"); got != 3 {
		t.Fatalf("Depth(leaf) = %d, want 3", got)
	}
	if got, want := MemberIDsLeafFirst(state, map[string]struct{}{"root": {}, "mid_b": {}, "mid_a": {}, "leaf": {}}), []string{"leaf", "mid_a", "mid_b", "root"}; !slices.Equal(got, want) {
		t.Fatalf("MemberIDsLeafFirst = %v, want %v", got, want)
	}
	for _, tc := range []struct {
		target  string
		members map[string]struct{}
		wantLC  Lifecycle
		wantOut string
	}{
		{"root", map[string]struct{}{"root": {}, "mid_a": {}}, LifecycleIdle, "cancelled_by_request"},
		{"mid_a", map[string]struct{}{"mid_a": {}, "mid_b": {}}, LifecycleRunning, "cancelled_by_request"},
		{"root", map[string]struct{}{"root": {}, "mid_b": {}}, LifecycleIdle, "already_idle"},
		{"missing", map[string]struct{}{"root": {}}, LifecycleIdle, "already_idle"},
	} {
		if lc, out := ClassifyStopAdmission(state, tc.target, tc.members); lc != tc.wantLC || out != tc.wantOut {
			t.Fatalf("ClassifyStopAdmission(%s) = (%q, %q), want (%q, %q)", tc.target, lc, out, tc.wantLC, tc.wantOut)
		}
	}
}

func TestBusyErrorSemantics(t *testing.T) {
	t.Parallel()
	for _, permanent := range []BusyReason{BusyClosing, BusyNotResumable} {
		err := BusyBecause(permanent)
		if !errors.Is(err, ErrTargetBusy) {
			t.Fatalf("%s must match ErrTargetBusy", permanent)
		}
		var busy BusyError
		if !errors.As(err, &busy) || busy.Guidance() != BusyDoNotRetry || busy.RetryAfter != 0 {
			t.Fatalf("%s busy = %#v, want do-not-retry with zero delay", permanent, busy)
		}
	}
	var fin BusyError
	if !errors.As(BusyBecause(BusyFinalizing), &fin) || fin.Guidance() != BusyRetryShortly || fin.RetryAfter != FinalizationRetryAfter {
		t.Fatalf("finalizing busy = %#v, want %v retry", fin, FinalizationRetryAfter)
	}
	var other BusyError
	if !errors.As(BusyBecause(BusyStopping), &other) || other.Guidance() != BusyRetryShortly || other.RetryAfter != BusyRetryAfter {
		t.Fatalf("stopping busy = %#v, want %v retry", other, BusyRetryAfter)
	}
}

func TestFormatJobStop(t *testing.T) {
	t.Parallel()
	reason := "done"
	got := FormatJobStop(JobStopResult{ID: "job1", Type: "shell", Status: "completed", Outcome: "completed_during_stop", Reason: &reason})
	if !strings.Contains(got, "shell") || !strings.Contains(got, "job1") || !strings.Contains(got, " · completed · ") || !strings.Contains(got, "completed_during_stop") || !strings.Contains(got, "done") {
		t.Fatalf("shell stop = %q", got)
	}
	if got = FormatJobStop(JobStopResult{JobID: "job2", Type: "shell", Status: "stopped", Outcome: "killed"}); !strings.Contains(got, "job2") {
		t.Fatalf("jobid fallback = %q", got)
	}
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", PreviousStatus: "running"}); !strings.Contains(got, "was running") {
		t.Fatalf("delegate with prev = %q", got)
	}
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", RequestedBy: "user"}); !strings.Contains(got, "requested by: user") {
		t.Fatalf("delegate requested = %q", got)
	}
	resumable := true
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Resumable: &resumable}); !strings.Contains(got, "resumable: yes") {
		t.Fatalf("delegate resumable yes = %q", got)
	}
	resumable = false
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Resumable: &resumable, NotResumableReason: "exhausted"}); !strings.Contains(got, "resumable: no (exhausted)") {
		t.Fatalf("delegate resumable no = %q", got)
	}
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Resumable: &resumable}); !strings.Contains(got, "resumable: no (not resumable)") {
		t.Fatalf("delegate resumable no default = %q", got)
	}
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", ScratchPath: "/tmp/scratch"}); !strings.Contains(got, "scratch: /tmp/scratch") {
		t.Fatalf("delegate scratch = %q", got)
	}
	got = FormatJobStop(JobStopResult{
		ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed",
		Worktree: &WorktreeReport{Path: "/wt", Branch: "br", HeadSHA: "abc", Ahead: 3, Dirty: true},
	})
	if !strings.Contains(got, "worktree:") || !strings.Contains(got, "path=/wt") || !strings.Contains(got, "branch=br") {
		t.Fatalf("delegate worktree = %q", got)
	}
	emptyReason := ""
	if got = FormatJobStop(JobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Reason: &emptyReason}); strings.Contains(got, "·  ·") {
		t.Fatalf("empty reason should not add empty part: %q", got)
	}
}

func TestJobListItemActivity(t *testing.T) {
	t.Parallel()
	sortAt := time.Date(2026, 8, 24, 12, 4, 0, 123, time.UTC)
	lastAt := time.Date(2026, 8, 24, 12, 3, 0, 456, time.UTC)
	endedAt := time.Date(2026, 8, 24, 12, 2, 0, 789, time.UTC)
	startedAt := time.Date(2026, 8, 24, 12, 1, 0, 321, time.UTC)
	lastRaw := lastAt.Format(time.RFC3339Nano)
	endedRaw := endedAt.Format(time.RFC3339Nano)
	startedRaw := startedAt.Format(time.RFC3339Nano)
	item := JobListEntry{LatestActivitySortAt: sortAt, LastActivity: &lastRaw, EndedAt: &endedRaw, StartedAt: startedRaw}
	if got := JobListItemActivity(item); !got.Equal(sortAt) {
		t.Fatalf("sort activity = %v, want %v", got, sortAt)
	}
	item.LatestActivitySortAt = time.Time{}
	if got := JobListItemActivity(item); !got.Equal(lastAt) {
		t.Fatalf("last activity = %v, want %v", got, lastAt)
	}
	item.LastActivity = nil
	if got := JobListItemActivity(item); !got.Equal(endedAt) {
		t.Fatalf("ended activity = %v, want %v", got, endedAt)
	}
	item.EndedAt = nil
	if got := JobListItemActivity(item); !got.Equal(startedAt) {
		t.Fatalf("started activity = %v, want %v", got, startedAt)
	}
	if got := JobListItemActivity(JobListEntry{}); !got.IsZero() {
		t.Fatal("should return zero time")
	}
	bad := "not-a-time"
	if got := JobListItemActivity(JobListEntry{LastActivity: &bad, EndedAt: &endedRaw, StartedAt: startedRaw}); !got.Equal(endedAt) {
		t.Fatalf("invalid LastActivity fallback = %v, want %v", got, endedAt)
	}
	empty := ""
	if got := JobListItemActivity(JobListEntry{LastActivity: &empty, EndedAt: &endedRaw, StartedAt: startedRaw}); !got.Equal(endedAt) {
		t.Fatalf("empty LastActivity fallback = %v, want %v", got, endedAt)
	}
}

type stubJobToolHost struct {
	listFn           func(jobview.Filter) (JobListSnapshot, error)
	jobStatusFn      func(string) (time.Time, *jobstore.JobRecord, error)
	delegateStatusFn func(string) (DelegateStatusSnapshot, error)
	stopJobFn        func(context.Context, string, bool, int) (jobstore.Status, *jobstore.JobRecord, error)
	stopDelegateFn   func(context.Context, string, int) (DelegateStopSnapshot, error)
}

func (s stubJobToolHost) ListJobs(filter jobview.Filter) (JobListSnapshot, error) {
	return s.listFn(filter)
}

func (s stubJobToolHost) JobStatus(jobID string) (time.Time, *jobstore.JobRecord, error) {
	return s.jobStatusFn(jobID)
}

func (s stubJobToolHost) DelegateStatus(delegateID string) (DelegateStatusSnapshot, error) {
	return s.delegateStatusFn(delegateID)
}

func (s stubJobToolHost) StopJob(ctx context.Context, jobID string, includeChildren bool, maxWaitMS int) (jobstore.Status, *jobstore.JobRecord, error) {
	return s.stopJobFn(ctx, jobID, includeChildren, maxWaitMS)
}

func (s stubJobToolHost) StopDelegate(ctx context.Context, delegateID string, maxWaitMS int) (DelegateStopSnapshot, error) {
	return s.stopDelegateFn(ctx, delegateID, maxWaitMS)
}

func TestJobToolLimits(t *testing.T) {
	t.Parallel()
	if got := JobListOutputMaxChars(nil); got != ToolResultDefaultMaxChars {
		t.Fatalf("JobListOutputMaxChars(nil) = %d, want %d", got, ToolResultDefaultMaxChars)
	}
	if got := JobToolResultMaxChars(nil, "job_status"); got != ToolResultDefaultMaxChars {
		t.Fatalf("JobToolResultMaxChars(nil) = %d, want %d", got, ToolResultDefaultMaxChars)
	}
	reg := tool.NewRegistry()
	if err := reg.Register(tool.RegisteredTool{
		Definition: tool.DefJobStatusNamed("communicate"),
		Limit:      schema.ToolOutputLimit{MaxChars: 100, Strategy: schema.TruncTail},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		t.Fatalf("register job_status: %v", err)
	}
	if got := JobToolResultMaxChars(reg, "job_status"); got != ToolResultMinJSONChars {
		t.Fatalf("clamped max chars = %d, want %d", got, ToolResultMinJSONChars)
	}
	EnforceJobToolJSONLimits(reg)
	if got := reg.Get("job_status").Limit.MaxChars; got != ToolResultMinJSONChars {
		t.Fatalf("enforced job_status limit = %d, want %d", got, ToolResultMinJSONChars)
	}
}

func TestExecJobListProjectsSortsAndPages(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	older := now.Add(-10 * time.Second)
	newer := now.Add(-2 * time.Second)
	host := stubJobToolHost{
		listFn: func(filter jobview.Filter) (JobListSnapshot, error) {
			return JobListSnapshot{
				Now: now,
				ShellRecords: []*jobstore.JobRecord{
					{JobID: "job_shell_1", Type: jobstore.JobShell, Status: jobstore.StatusRunning, StartedAt: older, LastActivity: &older, Command: "echo hi"},
					{JobID: "job_ignored", Type: jobstore.JobType(jobstore.DelegateResourceType), Status: jobstore.StatusRunning, StartedAt: now},
				},
				Delegates: []DelegateRow{
					{
						ID:               "dlg_1",
						Descriptor:       delegatestore.Descriptor{Name: "worker", AgentType: "general", OwnerSessionID: "sess_1"},
						Lifecycle:        LifecycleRunning,
						Phase:            delegatestore.PhaseRunning,
						CurrentRunOpen:   true,
						RunStartedAt:     newer,
						LatestActivityAt: newer,
						Resumable:        true,
					},
				},
				DelegationAllowance: 2,
			}, nil
		},
	}
	res, err := ExecJobList(host, map[string]any{"limit": 1, "offset": 0}, ToolResultDefaultMaxChars)
	if err != nil {
		t.Fatalf("ExecJobList: %v", err)
	}
	state := res.(tool.StateResult).State.(JobListResult)
	if state.Total != 2 || state.Count != 1 || state.DelegationAllowance != 2 {
		t.Fatalf("unexpected paging state: total=%d count=%d allowance=%d", state.Total, state.Count, state.DelegationAllowance)
	}
	if state.Items[0].ID != "dlg_1" {
		t.Fatalf("first sorted item = %q, want dlg_1", state.Items[0].ID)
	}
	if _, err := ExecJobList(host, map[string]any{"hub": true}, ToolResultDefaultMaxChars); err == nil {
		t.Fatal("expected hub arg error")
	}
}

func TestExecJobStatusDispatchesDelegateAndRejectsLegacy(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	started := now.Add(-3 * time.Second)
	host := stubJobToolHost{
		delegateStatusFn: func(id string) (DelegateStatusSnapshot, error) {
			return DelegateStatusSnapshot{
				Now: now,
				Row: DelegateRow{
					ID:               id,
					Descriptor:       delegatestore.Descriptor{ToolNameCeiling: []string{"shell"}},
					Lifecycle:        LifecycleRunning,
					Phase:            delegatestore.PhaseRunning,
					CurrentRunOpen:   true,
					RunStartedAt:     started,
					LatestActivityAt: started,
					Resumable:        true,
				},
				ToolNameMap: map[string]string{"shell": "bash"},
			}, nil
		},
		jobStatusFn: func(id string) (time.Time, *jobstore.JobRecord, error) {
			if id == "job_legacy" {
				return now, &jobstore.JobRecord{JobID: id, Type: jobstore.JobType(jobstore.DelegateResourceType), Status: jobstore.StatusCompleted}, nil
			}
			return now, &jobstore.JobRecord{JobID: id, Type: jobstore.JobShell, Status: jobstore.StatusCompleted, StartedAt: started}, nil
		},
	}
	if _, err := ExecJobStatus(host, map[string]any{"job_id": ""}, ToolResultDefaultMaxChars); err == nil {
		t.Fatal("expected empty job_id error")
	}
	if _, err := ExecJobStatus(host, map[string]any{"job_id": "job_legacy"}, ToolResultDefaultMaxChars); !errors.Is(err, errLegacyDelegateActivation) {
		t.Fatalf("legacy job error = %v, want %v", err, errLegacyDelegateActivation)
	}
	dlgRes, err := ExecJobStatus(host, map[string]any{"job_id": "dlg_42"}, ToolResultDefaultMaxChars)
	if err != nil {
		t.Fatalf("delegate status: %v", err)
	}
	dlgState := dlgRes.(tool.StateResult).State.(DelegateStatusResult)
	if dlgState.ID != "dlg_42" || !slices.Equal(dlgState.Tools, []string{"bash"}) || dlgState.RunningForMS == nil || *dlgState.RunningForMS != 3000 {
		t.Fatalf("unexpected delegate status: %+v", dlgState)
	}
	shellRes, err := ExecJobStatus(host, map[string]any{"job_id": "job_shell_1"}, ToolResultDefaultMaxChars)
	if err != nil {
		t.Fatalf("shell status: %v", err)
	}
	shellState := shellRes.(tool.StateResult).State.(jobview.JobStatus)
	if shellState.JobID != "job_shell_1" || shellState.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("unexpected shell status: %+v", shellState)
	}
}

func TestExecJobStopDelegateEvidenceAndShellOutcome(t *testing.T) {
	t.Parallel()
	meta, err := json.Marshal(TerminalPacketMetadata{
		ScratchPath: "/tmp/scratch",
		Worktree:    &TerminalWorktreeReport{Path: "/tmp/wt", Branch: "feat", HeadSHA: "abc", Ahead: 1, Dirty: true},
	})
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	host := stubJobToolHost{
		stopDelegateFn: func(_ context.Context, id string, maxWaitMS int) (DelegateStopSnapshot, error) {
			if maxWaitMS != 500 {
				t.Fatalf("maxWaitMS = %d, want 500", maxWaitMS)
			}
			return DelegateStopSnapshot{
				Result:      DelegateStopInput{ID: id, PreviousLifecycle: LifecycleRunning, Lifecycle: LifecycleIdle, Outcome: "cancelled_by_request"},
				Completed:   true,
				RequestedBy: "root",
				Row: &DelegateRow{
					ID:           id,
					Resumable:    true,
					LatestPacket: &delegatestore.TerminalPacket{Metadata: meta},
				},
			}, nil
		},
		stopJobFn: func(_ context.Context, id string, includeChildren bool, _ int) (jobstore.Status, *jobstore.JobRecord, error) {
			if !includeChildren {
				t.Fatal("expected includeChildren=true")
			}
			return jobstore.StatusRunning, &jobstore.JobRecord{JobID: id, Type: jobstore.JobShell, Status: jobstore.StatusCancelled, Reason: "stopped_by_parent"}, nil
		},
	}
	if _, err := ExecJobStop(context.Background(), host, map[string]any{"job_id": "job_1", "max_wait_ms": -1}, 0); err == nil {
		t.Fatal("expected negative max_wait_ms error")
	}
	dlgRes, err := ExecJobStop(context.Background(), host, map[string]any{"job_id": "dlg_9", "max_wait_ms": 500}, 0)
	if err != nil {
		t.Fatalf("stop delegate: %v", err)
	}
	dlgStop := dlgRes.(tool.StateResult).State.(JobStopResult)
	if dlgStop.ID != "dlg_9" || dlgStop.Status != string(LifecycleIdle) || dlgStop.ScratchPath != "/tmp/scratch" || dlgStop.Worktree == nil || dlgStop.Worktree.Branch != "feat" {
		t.Fatalf("unexpected delegate stop: %+v", dlgStop)
	}
	shellRes, err := ExecJobStop(context.Background(), host, map[string]any{"job_id": "job_2", "include_children": true}, 0)
	if err != nil {
		t.Fatalf("stop shell: %v", err)
	}
	shellStop := shellRes.(tool.StateResult).State.(JobStopResult)
	if shellStop.ID != "job_2" || shellStop.PreviousStatus != string(jobstore.StatusRunning) || shellStop.Status != string(jobstore.StatusCancelled) {
		t.Fatalf("unexpected shell stop: %+v", shellStop)
	}
}

func TestSandboxPrevalidator(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	validate := SandboxPrevalidator(reg)
	// Missing tool registration is a no-op.
	if err := validate(map[string]any{"sandbox": "restricted"}); err != nil {
		t.Fatalf("missing delegate registration returned error: %v", err)
	}
	if err := reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "delegate",
			Description: "test delegate tool",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt": map[string]any{"type": "string"},
				},
			},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := validate(map[string]any{"prompt": "hi"}); err != nil {
		t.Fatalf("allowed arg rejected: %v", err)
	}
	if err := validate(map[string]any{"prompt": "hi", "sandbox": "restricted"}); err == nil {
		t.Fatal("expected unavailable sandbox control to be rejected")
	}
}

func TestMarshalCreateResultDropOrder(t *testing.T) {
	t.Parallel()
	base := CreateResult{
		DelegateID:     "dlg_1",
		ChildSessionID: "sess_1",
		Type:           "delegate",
		Status:         "running",
		TranscriptRef:  "local:sess_1",
		Model:          strings.Repeat("m", 40),
		Sandbox:        &SandboxReport{Mode: strings.Repeat("s", 40), Network: true},
		ArtifactsDir:   "/tmp/" + strings.Repeat("a", 40),
		Worktree:       &WorktreeReport{Path: "/wt/" + strings.Repeat("w", 40)},
		Warnings:       []string{strings.Repeat("x", 40)},
		StartError:     strings.Repeat("e", 40),
	}
	const unbounded = 1 << 20
	steps := []struct {
		name string
		drop func(*CreateResult)
	}{
		{"full", func(*CreateResult) {}},
		{"start_error", func(r *CreateResult) { r.StartError = "" }},
		{"warnings", func(r *CreateResult) { r.Warnings = nil }},
		{"worktree", func(r *CreateResult) { r.Worktree = nil }},
		{"artifacts_dir", func(r *CreateResult) { r.ArtifactsDir = "" }},
		{"model", func(r *CreateResult) { r.Model = "" }},
		{"sandbox", func(r *CreateResult) { r.Sandbox = nil }},
	}
	remaining := base
	for _, step := range steps {
		step.drop(&remaining)
		want, err := MarshalCreateResult(remaining, unbounded)
		if err != nil {
			t.Fatalf("%s want: %v", step.name, err)
		}
		got, err := MarshalCreateResult(base, len(want))
		if err != nil {
			t.Fatalf("%s got: %v", step.name, err)
		}
		if got != want {
			t.Fatalf("%s: got %s, want %s", step.name, got, want)
		}
	}
}

func TestDeliveryID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		delegateID string
		generation uint64
		want       string
	}{
		{name: "nonzero_generation", delegateID: "dlg_1", generation: 3, want: "dlg_1/delivery/3"},
		{name: "zero_generation", delegateID: "dlg_1", generation: 0, want: "dlg_1/delivery/0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DeliveryID(tc.delegateID, tc.generation); got != tc.want {
				t.Fatalf("DeliveryID(%q, %d) = %q, want %q", tc.delegateID, tc.generation, got, tc.want)
			}
		})
	}
}

func TestSyntheticTerminalPackets(t *testing.T) {
	t.Parallel()
	t.Run("missing_terminal", func(t *testing.T) {
		t.Parallel()
		packet := MissingTerminalPacket()
		if packet.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("kind = %v", packet.Kind)
		}
		var msg string
		if err := json.Unmarshal(packet.Message, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !strings.Contains(msg, "without an accepted communicate result") {
			t.Fatalf("unexpected message: %q", msg)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		packet := StoppedTerminalPacket()
		if packet.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("kind = %v", packet.Kind)
		}
		var msg string
		if err := json.Unmarshal(packet.Message, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if msg != "stopped by parent" {
			t.Fatalf("expected 'stopped by parent', got %q", msg)
		}
		var metadata TerminalPacketMetadata
		if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, packet.Metadata)
		}
		if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != "stopped_by_parent" {
			t.Fatalf("metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
		}
	})
}

func TestIsMissingTerminalPacket(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		packet func() delegatestore.TerminalPacket
		want   bool
	}{
		{name: "missing_terminal", packet: MissingTerminalPacket, want: true},
		{name: "reported", packet: func() delegatestore.TerminalPacket {
			return delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
		}, want: false},
		{name: "with_structured_result", packet: func() delegatestore.TerminalPacket {
			p := MissingTerminalPacket()
			p.StructuredResult = json.RawMessage(`{}`)
			return p
		}, want: false},
		{name: "with_warnings", packet: func() delegatestore.TerminalPacket {
			p := MissingTerminalPacket()
			p.Warnings = []string{"warning"}
			return p
		}, want: false},
		{name: "with_metadata", packet: func() delegatestore.TerminalPacket {
			p := MissingTerminalPacket()
			p.Metadata = json.RawMessage(`{}`)
			return p
		}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsMissingTerminalPacket(tc.packet()); got != tc.want {
				t.Fatalf("IsMissingTerminalPacket = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTerminalErrorPacket(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		reason      string
		wantKind    delegatestore.PacketKind
		wantMsg     string
		checkMaxLen bool
	}{
		{name: "message", reason: "some error", wantKind: delegatestore.PacketTerminalError, wantMsg: "some error"},
		{name: "empty_default", reason: "", wantMsg: "delegate generation ended before reporting a result"},
		{name: "truncated", reason: strings.Repeat("x", FinishReasonLimit+100), checkMaxLen: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			packet := TerminalErrorPacket(tc.reason)
			if tc.wantKind != "" && packet.Kind != tc.wantKind {
				t.Fatalf("kind = %v, want %v", packet.Kind, tc.wantKind)
			}
			var msg string
			if err := json.Unmarshal(packet.Message, &msg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if tc.checkMaxLen {
				if len(msg) > FinishReasonLimit {
					t.Fatalf("expected truncation to %d, got %d", FinishReasonLimit, len(msg))
				}
				return
			}
			if msg != tc.wantMsg {
				t.Fatalf("msg = %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

func TestPacketDisposition(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		kind delegatestore.PacketKind
		want delegatestore.RunDisposition
	}{
		{name: "reported", kind: delegatestore.PacketReported, want: delegatestore.DispositionReported},
		{name: "terminal_error", kind: delegatestore.PacketTerminalError, want: delegatestore.DispositionTerminalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			packet := delegatestore.TerminalPacket{Kind: tc.kind}
			if got := PacketDisposition(packet); got != tc.want {
				t.Fatalf("PacketDisposition(%v) = %v, want %v", tc.kind, got, tc.want)
			}
		})
	}
}

func TestPreparedFinish(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	resumableTrue := true
	mustMeta := func(m TerminalPacketMetadata) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal metadata: %v", err)
		}
		return raw
	}
	cases := []struct {
		name            string
		packet          delegatestore.TerminalPacket
		wantOutcome     delegatestore.OutcomeStatus
		wantDisposition delegatestore.RunDisposition
		wantReason      string
		wantEndedAt     time.Time
		wantBudget      delegatestore.ExhaustionBudget
		wantLimit       int
		wantResumable   *bool
	}{
		{
			name:            "reported",
			packet:          delegatestore.TerminalPacket{Kind: delegatestore.PacketReported},
			wantOutcome:     delegatestore.OutcomeCompleted,
			wantDisposition: delegatestore.DispositionReported,
		},
		{
			name:        "missing_terminal",
			packet:      MissingTerminalPacket(),
			wantOutcome: delegatestore.OutcomeFailed,
			wantReason:  "missing_terminal",
		},
		{
			name:        "terminal_error_no_metadata",
			packet:      delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError},
			wantOutcome: delegatestore.OutcomeFailed,
			wantReason:  "terminal_error",
		},
		{
			name: "with_metadata",
			packet: delegatestore.TerminalPacket{
				Kind: delegatestore.PacketTerminalError,
				Metadata: mustMeta(TerminalPacketMetadata{
					RunEndedAt: now.Format(time.RFC3339Nano),
					Outcome:    delegatestore.OutcomeFailed,
					Reason:     "custom failure",
				}),
			},
			wantOutcome: delegatestore.OutcomeFailed,
			wantReason:  "custom failure",
			wantEndedAt: now,
		},
		{
			name: "cancelled",
			packet: delegatestore.TerminalPacket{
				Kind: delegatestore.PacketTerminalError,
				Metadata: mustMeta(TerminalPacketMetadata{
					Outcome: delegatestore.OutcomeCancelled,
					Reason:  "cancelled",
				}),
			},
			wantOutcome: delegatestore.OutcomeCancelled,
			wantReason:  "cancelled",
		},
		{
			name: "server_continuation_exhaustion",
			packet: delegatestore.TerminalPacket{
				Kind: delegatestore.PacketTerminalError,
				Metadata: mustMeta(TerminalPacketMetadata{
					Outcome:             delegatestore.OutcomeExhausted,
					ExhaustionBudget:    delegatestore.ExhaustionBudgetServerContinuations,
					ExhaustionLimit:     8,
					ExhaustionResumable: &resumableTrue,
				}),
			},
			wantOutcome:   delegatestore.OutcomeExhausted,
			wantReason:    "server_continuation_budget_exhausted",
			wantBudget:    delegatestore.ExhaustionBudgetServerContinuations,
			wantLimit:     8,
			wantResumable: &resumableTrue,
		},
		{
			name: "cancelled_wrong_reason",
			packet: delegatestore.TerminalPacket{
				Kind: delegatestore.PacketTerminalError,
				Metadata: mustMeta(TerminalPacketMetadata{
					Outcome: delegatestore.OutcomeCancelled,
					Reason:  "other_reason",
				}),
			},
			wantOutcome: delegatestore.OutcomeFailed,
		},
		{
			name:        "invalid_metadata",
			packet:      delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: json.RawMessage("invalid")},
			wantOutcome: delegatestore.OutcomeFailed,
			wantReason:  "terminal_error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			finish := PreparedFinish(tc.packet)
			if finish.Outcome != tc.wantOutcome {
				t.Fatalf("outcome = %v, want %v", finish.Outcome, tc.wantOutcome)
			}
			if tc.wantDisposition != "" && finish.Disposition != tc.wantDisposition {
				t.Fatalf("disposition = %v, want %v", finish.Disposition, tc.wantDisposition)
			}
			if tc.wantReason != "" && finish.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", finish.Reason, tc.wantReason)
			}
			if !tc.wantEndedAt.IsZero() && !finish.EndedAt.Equal(tc.wantEndedAt) {
				t.Fatalf("endedAt = %v, want %v", finish.EndedAt, tc.wantEndedAt)
			}
			if tc.wantBudget != "" && finish.ExhaustionBudget != tc.wantBudget {
				t.Fatalf("exhaustionBudget = %q, want %q", finish.ExhaustionBudget, tc.wantBudget)
			}
			if tc.wantLimit != 0 && finish.ExhaustionLimit != tc.wantLimit {
				t.Fatalf("exhaustionLimit = %d, want %d", finish.ExhaustionLimit, tc.wantLimit)
			}
			if tc.wantResumable != nil {
				if finish.ExhaustionResumable == nil || *finish.ExhaustionResumable != *tc.wantResumable {
					t.Fatalf("exhaustionResumable = %v, want %v", finish.ExhaustionResumable, *tc.wantResumable)
				}
			}
		})
	}
}

func TestCloneTerminalPacket(t *testing.T) {
	t.Parallel()
	t.Run("deep_copy_slices_and_raw", func(t *testing.T) {
		t.Parallel()
		original := delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketTerminalError,
			Message:  json.RawMessage(`"original"`),
			Warnings: []string{"w1"},
			Metadata: json.RawMessage(`{"key":"val"}`),
		}
		clone := CloneTerminalPacket(original)
		if clone.Kind != original.Kind {
			t.Fatalf("kind mismatch")
		}
		clone.Message[0] = 'X'
		if original.Message[0] == 'X' {
			t.Fatalf("expected Message to be deep-copied")
		}
		clone.Warnings[0] = "modified"
		if original.Warnings[0] == "modified" {
			t.Fatalf("expected Warnings to be deep-copied")
		}
	})
	t.Run("structured_result_valid_cloned", func(t *testing.T) {
		t.Parallel()
		valid := true
		original := delegatestore.TerminalPacket{
			StructuredResult:      json.RawMessage(`{}`),
			StructuredResultValid: &valid,
		}
		clone := CloneTerminalPacket(original)
		if clone.StructuredResultValid == nil || !*clone.StructuredResultValid {
			t.Fatalf("expected StructuredResultValid to be cloned")
		}
		*clone.StructuredResultValid = false
		if !*original.StructuredResultValid {
			t.Fatalf("expected original to be unaffected")
		}
	})
	t.Run("nil_structured_result_valid", func(t *testing.T) {
		t.Parallel()
		original := delegatestore.TerminalPacket{StructuredResultValid: nil}
		clone := CloneTerminalPacket(original)
		if clone.StructuredResultValid != nil {
			t.Fatalf("expected nil preserved")
		}
	})
}

func TestRunFinishedEvent(t *testing.T) {
	t.Parallel()
	t.Run("with_packet", func(t *testing.T) {
		t.Parallel()
		lease := Lease{DelegateID: "dlg_1", Generation: 5}
		now := time.Date(2025, 6, 15, 10, 0, 0, 0, time.UTC)
		packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"err"`)}
		event := RunFinishedEvent(lease, delegatestore.OutcomeFailed, delegatestore.DispositionTerminalError, "test_reason", now, "del_1", packet)
		if event.Kind != delegatestore.EventDelegateRunFinished {
			t.Fatalf("kind = %v", event.Kind)
		}
		if event.DelegateID != "dlg_1" {
			t.Fatalf("delegateID = %q", event.DelegateID)
		}
		if event.RunFinished == nil {
			t.Fatalf("expected RunFinished")
		}
		if event.RunFinished.Generation != 5 {
			t.Fatalf("generation = %d", event.RunFinished.Generation)
		}
		if event.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
			t.Fatalf("outcome = %v", event.RunFinished.Outcome.Status)
		}
		if event.RunFinished.Outcome.Reason != "test_reason" {
			t.Fatalf("reason = %q", event.RunFinished.Outcome.Reason)
		}
		if !event.RunFinished.Outcome.EndedAt.Equal(now) {
			t.Fatalf("endedAt = %v", event.RunFinished.Outcome.EndedAt)
		}
		if event.RunFinished.Disposition != delegatestore.DispositionTerminalError {
			t.Fatalf("disposition = %v", event.RunFinished.Disposition)
		}
		if event.RunFinished.DeliveryID != "del_1" {
			t.Fatalf("deliveryID = %q", event.RunFinished.DeliveryID)
		}
		if event.RunFinished.Packet == nil {
			t.Fatalf("expected packet")
		}
	})
	t.Run("nil_packet", func(t *testing.T) {
		t.Parallel()
		lease := Lease{DelegateID: "dlg_1", Generation: 1}
		event := RunFinishedEvent(lease, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "done", time.Now(), "del_1", nil)
		if event.RunFinished.Packet != nil {
			t.Fatalf("expected nil packet")
		}
	})
}

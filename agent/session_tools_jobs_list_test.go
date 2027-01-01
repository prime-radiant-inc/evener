package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"

	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func jobListState(t *testing.T, s *Session, args map[string]any) jobListResult {
	t.Helper()
	value, err := jobListTool(s, args, 1<<20)
	if err != nil {
		t.Fatalf("jobListTool: %v", err)
	}
	stateResult, ok := value.(toolpkg.StateResult)
	if !ok {
		t.Fatalf("jobListTool result = %T, want StateResult", value)
	}
	result, ok := stateResult.State.(jobListResult)
	if !ok {
		t.Fatalf("jobListTool state = %T, want jobListResult", stateResult.State)
	}
	return result
}

func TestJobListIncludesDelegateWithoutActivationAlias(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	started := time.Unix(100, 0).UTC()
	seedStableToolDelegate(t, s, "dlg_listed", "", started, started.Add(time.Second))

	result := jobListState(t, s, nil)
	if len(result.Items) != 1 {
		t.Fatalf("job_list items = %#v, want one stable delegate", result.Items)
	}
	item := result.Items[0]
	if item.ID != "dlg_listed" || item.Kind != jobstore.DelegateResourceType || item.Type != jobstore.DelegateResourceType {
		t.Fatalf("stable delegate row = %#v", item)
	}
	if item.JobID != "" || item.ParentJobID != nil {
		t.Fatalf("stable delegate row exposes activation aliases: %#v", item)
	}
}

func TestJobListRowIsLean(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "lean shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })

	result := jobListState(t, s, nil)
	if len(result.Items) != 1 {
		t.Fatalf("job_list items = %#v, want one shell", result.Items)
	}
	item := result.Items[0]
	if item.ID != record.JobID || item.Type != string(jobstore.JobShell) || item.TranscriptRef == nil || *item.TranscriptRef != jobstore.ShellTranscriptRef(record.JobID) || item.Resumable != nil {
		t.Fatalf("lean shell row = %#v", item)
	}
	rendered := formatJobList(result, jobToolResultDefaultMaxChar)
	for _, banned := range []string{"visible_to_session_id", "null", "{"} {
		if strings.Contains(rendered, banned) {
			t.Fatalf("lean job_list output contains %q:\n%s", banned, rendered)
		}
	}
	if !strings.Contains(rendered, "lean shell") || !strings.Contains(rendered, "bytes") {
		t.Fatalf("shell row lacks label or output size:\n%s", rendered)
	}
	if !strings.Contains(rendered, "transcript_ref "+jobstore.ShellTranscriptRef(record.JobID)) {
		t.Fatalf("shell row lacks transcript_ref:\n%s", rendered)
	}
}

func TestJobListDefaultListingOmitsDepth(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 1", Description: "job"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })
	value, err := jobListTool(s, nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(handlerJSON(t, value)), `"depth"`) {
		t.Fatalf("default job_list output contains depth: %s", handlerJSON(t, value))
	}
}

func TestJobListWatchesOmittedWhenNoneConfigured(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	result := jobListState(t, s, nil)
	if len(result.Watches) != 0 || len(result.RecentWatches) != 0 {
		t.Fatalf("idle job_list supervision = watches %#v recent %#v", result.Watches, result.RecentWatches)
	}
}

func TestJobListEnumeratesActiveWatch(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "watched shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })
	if _, err := s.jobManager.configureWatch(watch.Request{Target: record.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatal(err)
	}
	result := jobListState(t, s, nil)
	if len(result.Watches) != 1 || result.Watches[0].Source != record.JobID || result.Watches[0].Condition != "output_match: ready" {
		t.Fatalf("active watches = %#v", result.Watches)
	}
	if _, err := time.Parse(time.RFC3339Nano, result.Watches[0].CreatedAt); err != nil {
		t.Fatalf("watch created_at = %q: %v", result.Watches[0].CreatedAt, err)
	}
}

func TestJobListWatchReflectsDeliveries(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.jobManager.enqueue = func(delivery.JobNotification) {}
	installWatchBelowValidation(t, s.jobManager, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	for range 3 {
		onSessionEventKD(s.jobManager, events.EventCommunicate, nil)
	}
	result := jobListState(t, s, nil)
	if len(result.Watches) != 1 || result.Watches[0].Deliveries != 3 {
		t.Fatalf("watch deliveries = %#v, want 3", result.Watches)
	}
}

func TestJobListReportsDelegationAllowance(t *testing.T) {
	t.Parallel()
	// Reported exactly when some legal grant lets the child delegate, matching
	// the delegate schema's own elision of the parameter.
	for _, tc := range []struct{ own, want int }{{2, 2}, {3, 3}, {1, 0}, {0, 0}} {
		s := newTestSession(t)
		s.delegationAllowance = tc.own
		if result := jobListState(t, s, nil); result.DelegationAllowance != tc.want {
			t.Errorf("allowance %d: delegation_allowance reported %d, want %d", tc.own, result.DelegationAllowance, tc.want)
		}
	}
}

func TestJobListSurfacesRecentWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })
	res, err := s.jobManager.configureWatch(watch.Request{Target: record.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.jobManager.clearWatchByID(res.WatchID); err != nil {
		t.Fatal(err)
	}
	result := jobListState(t, s, nil)
	if len(result.RecentWatches) != 1 || result.RecentWatches[0].Source != record.JobID || result.RecentWatches[0].EndReason != "cleared" {
		t.Fatalf("recent watches = %#v", result.RecentWatches)
	}
}

func seedShellJobRecords(t *testing.T, s *Session, count int) {
	t.Helper()
	base := time.Unix(1_700_000_000, 0).UTC()
	for i := range count {
		started := base.Add(time.Duration(i) * time.Second)
		jobID := fmt.Sprintf("job_seed_%03d", i)
		if err := s.jobManager.appendJobEvents([]jobstore.Event{
			{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started},
			{Kind: jobstore.EventJobFinished, TS: started, JobID: jobID, Status: jobstore.StatusCompleted},
		}); err != nil {
			t.Fatalf("seed job %d: %v", i, err)
		}
	}
}

func callJobListText(t *testing.T, s *Session, argsJSON string) string {
	t.Helper()
	call := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(argsJSON)})
	if call.IsError {
		t.Fatalf("job_list returned error: %s", call.Output)
	}
	return call.Output
}

func TestJobListOffsetWindowing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedShellJobRecords(t, s, 120)
	for args, want := range map[string]string{
		`{"limit":50,"offset":50}`:  "showing 51-100 of 120 jobs.",
		`{"limit":50,"offset":100}`: "showing 101-120 of 120 jobs.",
		`{"limit":100}`:             "showing 1-100 of 120 jobs.",
		`{"limit":50,"offset":150}`: "showing none of 120 jobs (offset 150 past end).",
	} {
		if output := callJobListText(t, s, args); !strings.Contains(output, want) {
			t.Fatalf("job_list %s lacks %q:\n%s", args, want, output)
		}
	}
	call := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(`{"offset":-1}`)})
	if !call.IsError {
		t.Fatal("negative offset accepted")
	}
}

func TestJobListShowsTurnSlotOccupancy(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.driveCounter = supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns)
	t.Cleanup(func() {
		s.delegateController.mu.Lock()
		s.delegateController.releaseCapacityLocked(delegateTurnCapacity)
		s.delegateController.mu.Unlock()
	})
	s.delegateController.mu.Lock()
	reserved := s.delegateController.reserveCapacityLocked(delegateTurnCapacity)
	s.delegateController.mu.Unlock()
	if !reserved {
		t.Fatal("setup reserves failed")
	}
	slot, ok := s.reserveDriveSlot()
	if !ok {
		t.Fatal("setup reserves failed")
	}
	t.Cleanup(slot.Release)
	output := callJobListText(t, s, `{}`)
	if !strings.Contains(output, "delegate turn slots: 1/50 in use (1 jobs, 1 drive turns).") {
		t.Fatalf("occupancy line missing: %q", output)
	}
}

func TestJobListDelegateByteCountsAndPhase(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	started := time.Unix(100, 0).UTC()
	ended := started.Add(time.Second)

	seedStableToolRunningDelegate(t, s, "dlg_run", "", started)
	seedStableToolDelegate(t, s, "dlg_done", "", started, ended)

	result := jobListState(t, s, nil)
	if len(result.Items) != 2 {
		t.Fatalf("job_list items = %d, want 2", len(result.Items))
	}

	var runItem, doneItem *jobListEntry
	for i := range result.Items {
		switch result.Items[i].ID {
		case "dlg_run":
			runItem = &result.Items[i]
		case "dlg_done":
			doneItem = &result.Items[i]
		}
	}
	if runItem == nil || doneItem == nil {
		t.Fatalf("missing expected delegates: %#v", result.Items)
	}
	if runItem.Phase != "running" {
		t.Errorf("running delegate phase = %q, want running", runItem.Phase)
	}
	if doneItem.Phase != "idle" {
		t.Errorf("finished delegate phase = %q, want idle", doneItem.Phase)
	}

	output := callJobListText(t, s, `{}`)
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "dlg_run") {
			if strings.Contains(line, "bytes") {
				t.Errorf("running delegate must omit bytes token entirely: %q", line)
			}
			if !strings.Contains(line, "phase running") {
				t.Errorf("running delegate lacks phase: %q", line)
			}
			if !strings.Contains(line, "running_for_ms") || !strings.Contains(line, "quiet_for_ms") {
				t.Errorf("running delegate lacks running/quiet clocks: %q", line)
			}
			if !strings.Contains(line, "transcript_ref local:child-dlg_run") {
				t.Errorf("running delegate lacks transcript_ref: %q", line)
			}
		}
		if strings.HasPrefix(line, "dlg_done") {
			if strings.Contains(line, "bytes") {
				t.Errorf("finished delegate must omit bytes token entirely: %q", line)
			}
			if !strings.Contains(line, "phase idle") {
				t.Errorf("finished delegate lacks phase: %q", line)
			}
			if !strings.Contains(line, "transcript_ref local:child-dlg_done") {
				t.Errorf("finished delegate lacks transcript_ref: %q", line)
			}
		}
	}
}

func TestJobListRowRendersOrientationFieldsShell(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "running shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })

	output := callJobListText(t, s, `{}`)
	var shellLine string
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, record.JobID) {
			shellLine = line
			break
		}
	}
	if shellLine == "" {
		t.Fatalf("job_list output missing shell row: %q", output)
	}
	if !strings.Contains(shellLine, "phase process_running") {
		t.Errorf("shell row lacks phase: %q", shellLine)
	}
	if !strings.Contains(shellLine, "running_for_ms") {
		t.Errorf("shell row lacks running_for_ms: %q", shellLine)
	}
	if !strings.Contains(shellLine, "quiet_for_ms") {
		t.Errorf("shell row lacks quiet_for_ms: %q", shellLine)
	}
	if !strings.Contains(shellLine, "transcript_ref "+jobstore.ShellTranscriptRef(record.JobID)) {
		t.Errorf("shell row lacks transcript_ref: %q", shellLine)
	}
}

func TestJobListFiltersWithoutReDecodingUnchangedHistoricalJobs(t *testing.T) {
	// Not parallel: wraps package-level jobstore.DecodeJournalEvent and uses testing.AllocsPerRun.
	s := newTestSession(t)
	base := time.Unix(1_700_000_000, 0).UTC()
	appendCompletedShellBatch := func(startIdx, endIdx int) {
		t.Helper()
		events := make([]jobstore.Event, 0, 2*(endIdx-startIdx))
		for i := startIdx; i < endIdx; i++ {
			started := base.Add(time.Duration(i) * time.Second)
			ended := started.Add(time.Second)
			jobID := fmt.Sprintf("job_hist_%03d", i)
			events = append(events,
				jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
					Command: fmt.Sprintf("cmd_%03d", i), Description: fmt.Sprintf("desc_%03d", i),
					OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
				},
				jobstore.Event{
					Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &ended,
				},
			)
		}
		if err := s.jobManager.appendJobEvents(events); err != nil {
			t.Fatal(err)
		}
	}

	const (
		smallHistory = 10
		largeHistory = 210
		liveJobID    = "job_live_running"
	)
	appendCompletedShellBatch(0, smallHistory)

	liveStarted := base.Add(time.Hour)
	journalJob(t, s.jobManager, liveJobID, s.ID(), "", liveStarted)
	_ = runLiveJob(s.jobManager, liveJobID, "")
	liveRun, _, _ := s.jobManager.recordForRead(liveJobID)
	liveRec := liveRun.Rec
	liveRec.OwnerSessionID = s.ID()
	liveRec.VisibleToSession = s.ID()
	liveRec.StartedAt = liveStarted
	liveRec.Command = "sleep 30"
	liveRec.Description = "desc_running"

	dlgStarted := base.Add(2 * time.Hour)
	seedStableToolRunningDelegate(t, s, "dlg_running", "", dlgStarted)
	seedStableToolDelegate(t, s, "dlg_completed", "", dlgStarted, dlgStarted.Add(time.Second))

	if _, _, err := s.jobManager.listing().ListPage(jobview.Filter{}); err != nil {
		t.Fatal(err)
	}

	var decoded atomic.Int64
	oldDecode := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = oldDecode })

	itemIDs := func(items []jobListEntry) []string {
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		slices.Sort(ids)
		return ids
	}
	// Average allocations over many calls so incidental allocations dilute
	// well below the per-call growth bound.
	const allocRuns = 50
	measureFiltered := func(args map[string]any, wantIDs []string) float64 {
		t.Helper()
		var got jobListResult
		allocs := testing.AllocsPerRun(allocRuns, func() {
			got = jobListState(t, s, args)
		})
		if got.Total != len(wantIDs) || !slices.Equal(itemIDs(got.Items), wantIDs) {
			t.Fatalf("job_list(%v) = total %d ids %v, want %v", args, got.Total, itemIDs(got.Items), wantIDs)
		}
		return allocs
	}

	wantRunning := []string{"dlg_running", liveJobID}
	wantDelegates := []string{"dlg_completed", "dlg_running"}
	runningArgs := map[string]any{"status": []any{"running"}, "limit": 10}
	delegateArgs := map[string]any{"type": []any{"delegate"}, "limit": 10}

	smallRunningAllocs := measureFiltered(runningArgs, wantRunning)
	smallDelegateAllocs := measureFiltered(delegateArgs, wantDelegates)
	if got := decoded.Load(); got != 0 {
		t.Fatalf("warm small-history job_list decoded %d events, want 0", got)
	}

	// Grow nonmatching completed shell history by 200 rows, warm the fold once,
	// and verify filtered queries neither decode journal lines nor scale
	// allocations with nonmatching historical rows.
	jobstore.DecodeJournalEvent = oldDecode
	appendCompletedShellBatch(smallHistory, largeHistory)
	if _, _, err := s.jobManager.listing().ListPage(jobview.Filter{}); err != nil {
		t.Fatal(err)
	}
	decoded.Store(0)
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}

	largeRunningAllocs := measureFiltered(runningArgs, wantRunning)
	largeDelegateAllocs := measureFiltered(delegateArgs, wantDelegates)
	t.Logf("filtered job_list allocs: running small=%.0f large=%.0f; delegate small=%.0f large=%.0f",
		smallRunningAllocs, largeRunningAllocs, smallDelegateAllocs, largeDelegateAllocs)
	if largeRunningAllocs > smallRunningAllocs+10 {
		t.Fatalf("running job_list allocations grew with nonmatching history: %d completed shells=%.0f, %d completed shells=%.0f",
			smallHistory, smallRunningAllocs, largeHistory, largeRunningAllocs)
	}
	if largeDelegateAllocs > smallDelegateAllocs+10 {
		t.Fatalf("delegate job_list allocations grew with nonmatching history: %d completed shells=%.0f, %d completed shells=%.0f",
			smallHistory, smallDelegateAllocs, largeHistory, largeDelegateAllocs)
	}

	completedShells := jobListState(t, s, map[string]any{"status": []any{"completed"}, "type": []any{"shell"}, "limit": 5})
	if completedShells.Total != largeHistory || len(completedShells.Items) != 5 {
		t.Fatalf("completed shell job_list = total %d count %d, want total %d count 5",
			completedShells.Total, len(completedShells.Items), largeHistory)
	}
	if completedShells.Items[0].Command == nil || *completedShells.Items[0].Command == "" || completedShells.Items[0].Description == "" {
		t.Fatalf("completed shell item missing command or description: %#v", completedShells.Items[0])
	}
	if got := decoded.Load(); got != 0 {
		t.Fatalf("warm large-history job_list decoded %d events, want 0", got)
	}
}

// TestCovJobListFilterFromArgs covers jobListFilterFromArgs.
func TestCovJobListFilterFromArgs(t *testing.T) {
	t.Parallel()
	// Default filter.
	f, err := jobListFilterFromArgs(map[string]any{})
	if err != nil || f.Limit != defaultJobListLimit || f.Offset != 0 {
		t.Fatalf("default filter = %+v, err = %v", f, err)
	}

	// Custom limit and offset.
	f, err = jobListFilterFromArgs(map[string]any{"limit": 5, "offset": 10})
	if err != nil || f.Limit != 5 || f.Offset != 10 {
		t.Fatalf("custom filter = %+v, err = %v", f, err)
	}

	// Limit exceeding max.
	f, err = jobListFilterFromArgs(map[string]any{"limit": maxJobListLimit + 100})
	if err != nil || f.Limit != maxJobListLimit {
		t.Fatalf("clamped limit = %d, err = %v", f.Limit, err)
	}

	// Limit <= 0 error.
	_, err = jobListFilterFromArgs(map[string]any{"limit": 0})
	if err == nil || !strings.Contains(err.Error(), "limit must be greater than 0") {
		t.Fatalf("expected limit error, got %v", err)
	}
	_, err = jobListFilterFromArgs(map[string]any{"limit": -1})
	if err == nil {
		t.Fatal("expected error for negative limit")
	}

	// Negative offset error.
	_, err = jobListFilterFromArgs(map[string]any{"offset": -1})
	if err == nil || !strings.Contains(err.Error(), "offset must be non-negative") {
		t.Fatalf("expected offset error, got %v", err)
	}

	// Statuses and types.
	f, err = jobListFilterFromArgs(map[string]any{
		"status":              []any{"running", "completed"},
		"type":                []any{"shell"},
		"include_nested":      true,
		"include_descendants": true,
	})
	if err != nil || !reflect.DeepEqual(f.Statuses, []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}) || !reflect.DeepEqual(f.Types, []jobstore.JobType{jobstore.JobShell}) || !f.IncludeNested || !f.IncludeDescendants {
		t.Fatalf("statuses/types filter = %+v, err = %v", f, err)
	}
}

// TestCovJobListItemActivity covers jobListItemActivity.
func TestCovJobListItemActivity(t *testing.T) {
	t.Parallel()
	// LatestActivitySortAt set — returned directly.
	sortAt := time.Date(2026, 8, 24, 12, 4, 0, 123, time.UTC)
	lastAt := time.Date(2026, 8, 24, 12, 3, 0, 456, time.UTC)
	endedAt := time.Date(2026, 8, 24, 12, 2, 0, 789, time.UTC)
	startedAt := time.Date(2026, 8, 24, 12, 1, 0, 321, time.UTC)
	lastRaw := lastAt.Format(time.RFC3339Nano)
	endedRaw := endedAt.Format(time.RFC3339Nano)
	startedRaw := startedAt.Format(time.RFC3339Nano)
	item := jobListEntry{LatestActivitySortAt: sortAt, LastActivity: &lastRaw, EndedAt: &endedRaw, StartedAt: startedRaw}
	if got := jobListItemActivity(item); !got.Equal(sortAt) {
		t.Fatalf("sort activity = %v, want %v", got, sortAt)
	}

	// Without the explicit sort field, LastActivity wins over both fallbacks.
	item.LatestActivitySortAt = time.Time{}
	if got := jobListItemActivity(item); !got.Equal(lastAt) {
		t.Fatalf("last activity = %v, want %v", got, lastAt)
	}

	// EndedAt wins when LastActivity is absent.
	item.LastActivity = nil
	if got := jobListItemActivity(item); !got.Equal(endedAt) {
		t.Fatalf("ended activity = %v, want %v", got, endedAt)
	}

	// StartedAt is the final timestamp fallback.
	item.EndedAt = nil
	if got := jobListItemActivity(item); !got.Equal(startedAt) {
		t.Fatalf("started activity = %v, want %v", got, startedAt)
	}

	// Nothing set — zero time.
	item = jobListEntry{}
	got := jobListItemActivity(item)
	if !got.IsZero() {
		t.Fatal("should return zero time")
	}

	// Invalid LastActivity falls through to the exact EndedAt value.
	bad := "not-a-time"
	item = jobListEntry{LastActivity: &bad, EndedAt: &endedRaw, StartedAt: startedRaw}
	got = jobListItemActivity(item)
	if !got.Equal(endedAt) {
		t.Fatalf("invalid LastActivity fallback = %v, want %v", got, endedAt)
	}

	// Empty LastActivity also falls through to the exact EndedAt value.
	empty := ""
	item = jobListEntry{LastActivity: &empty, EndedAt: &endedRaw, StartedAt: startedRaw}
	got = jobListItemActivity(item)
	if !got.Equal(endedAt) {
		t.Fatalf("empty LastActivity fallback = %v, want %v", got, endedAt)
	}
}

// TestShortTimestamp covers shortTimestamp.
func TestShortTimestamp(t *testing.T) {
	t.Parallel()
	// Empty string.
	if got := shortTimestamp(""); got != "" {
		t.Fatalf("empty: %q", got)
	}
	// Invalid timestamp.
	if got := shortTimestamp("not a timestamp"); got != "" {
		t.Fatalf("invalid: %q", got)
	}
	// Valid timestamp.
	if got := shortTimestamp("2026-01-15T10:30:00Z"); got != "2026-01-15 10:30" {
		t.Fatalf("valid: %q", got)
	}
}

// TestCovProjectDelegateListItem is a helper test covering the projection
// of a stable delegate into a job list entry (used by job_list).
func TestCovProjectDelegateListItem(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	startedAt := now.Add(-10 * time.Second)
	endedAt := now.Add(-2 * time.Second)
	latestActivityAt := now.Add(-3 * time.Second)
	entry := projectDelegateListItem(now, delegateVisibleRow{
		depth: 2,
		snapshot: delegateSnapshot{
			id: "dlg_1", parentID: "dlg_parent", lifecycle: delegateLifecycleIdle,
			runStartedAt: startedAt, latestActivityAt: latestActivityAt,
			resumable: false, notResumableReason: "exhausted", transcriptRef: "local:child_1",
			descriptor: delegatestore.Descriptor{
				Description: "worker", OwnerSessionID: "owner", VisibleSessionID: "visible",
				Task: "do work", AgentType: "researcher", ResolvedModel: "model-x",
				Config: schema.ConfigSnapshot{ReasoningEffort: "high"},
			},
			lastOutcome: &delegatestore.Outcome{Reason: "budget", EndedAt: endedAt, ExhaustionBudget: delegatestore.ExhaustionBudgetTurns, ExhaustionLimit: 42},
		},
	})
	if entry.ID != "dlg_1" || entry.Kind != "delegate" || entry.Type != "delegate" || entry.Status != string(delegateLifecycleIdle) || entry.Description != "worker" || entry.OwnerSessionID != "owner" || entry.VisibleToSessionID != "visible" {
		t.Fatalf("projected identity = %+v", entry)
	}
	if entry.TranscriptRef == nil || *entry.TranscriptRef != "local:child_1" || entry.Resumable == nil || *entry.Resumable || entry.NotResumableReason == nil || *entry.NotResumableReason != "exhausted" {
		t.Fatalf("projected resume fields = %+v", entry)
	}
	if entry.StartedAt != startedAt.Format(time.RFC3339Nano) || entry.DurationMS == nil || *entry.DurationMS != 8000 || entry.LastActivity == nil || *entry.LastActivity != latestActivityAt.Format(time.RFC3339Nano) || !entry.LatestActivitySortAt.Equal(latestActivityAt) {
		t.Fatalf("projected timing = %+v", entry)
	}
	if entry.Depth != 2 || entry.Task != "do work" || entry.AgentType != "researcher" || entry.Model != "model-x" || entry.ReasoningEffort != "high" || entry.ParentDelegateID == nil || *entry.ParentDelegateID != "dlg_parent" {
		t.Fatalf("projected delegate fields = %+v", entry)
	}
	if entry.Reason == nil || *entry.Reason != "budget" || entry.EndedAt == nil || *entry.EndedAt != endedAt.Format(time.RFC3339Nano) || entry.ExhaustionBudget != string(delegatestore.ExhaustionBudgetTurns) || entry.ExhaustionLimit != 42 {
		t.Fatalf("projected outcome = %+v", entry)
	}
}

package agent

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestProjectActivitySession_ProjectsDelegateAndShell(t *testing.T) {
	t.Parallel()
	child := &activitySessionSnapshot{
		SessionID: "child", Ref: "local:child", Label: "Child",
		Jobs: activityJobListFromEvents(t,
			jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_child", Type: jobstore.JobShell, OwnerSessionID: "child"},
			jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_child", Status: jobstore.StatusCompleted},
		),
	}
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", Label: "Root", RootID: "root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_root", Type: jobstore.JobShell, OwnerSessionID: "root"}),
		Delegates: map[string]delegateSnapshot{
			"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "inspect child"),
		},
		Children: map[string]*activitySessionSnapshot{"child": child},
	}
	got := projectActivitySession(snap, newActivityBudget())
	if len(got.Entries) != 2 || got.Entries[0].Job == nil || got.Entries[1].Delegate == nil {
		t.Fatalf("entries = %+v, want shell plus stable delegate", got.Entries)
	}
	delegate := got.Entries[1].Delegate
	if delegate.DelegateID != "dlg_1" || delegate.ChildSessionID != "child" || delegate.ChildRef != "local:child" || delegate.Mandate != "inspect child" || delegate.Child == nil {
		t.Fatalf("delegate = %+v", delegate)
	}
	if delegate.Child.Entries[0].Job.OwnerSessionID != "child" {
		t.Fatalf("child owner = %+v", delegate.Child.Entries[0].Job)
	}
}

func TestProjectActivitySession_UnavailableStableChildPreservesDelegate(t *testing.T) {
	t.Parallel()
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{
			"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "inspect child"),
		},
		Errors: map[string]error{"child": errActivityHistoryUnavailable},
	}
	got := projectActivitySession(snap, newActivityBudget())
	if len(got.Entries) != 1 || got.Entries[0].Delegate == nil {
		t.Fatalf("entries = %+v, want retained delegate", got.Entries)
	}
	delegate := got.Entries[0].Delegate
	if delegate.Child != nil || delegate.Branch.Error == "" || got.Aggregate != "working" || got.Counts.Active != 1 || got.Counts.Complete {
		t.Fatalf("delegate = %+v aggregate=%q counts=%+v", delegate, got.Aggregate, got.Counts)
	}
}

func TestActivityChildSessionForStableRejectsMalformedLinks(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		row  delegateSnapshot
	}{
		{name: "missing child", row: delegateSnapshot{id: "dlg_1", descriptor: delegatestore.Descriptor{TranscriptRef: "local:child"}}},
		{name: "missing ref", row: delegateSnapshot{id: "dlg_1", descriptor: delegatestore.Descriptor{ChildSessionID: "child"}}},
		{name: "mismatched ref", row: delegateSnapshot{id: "dlg_1", descriptor: delegatestore.Descriptor{ChildSessionID: "child", TranscriptRef: "local:other"}}},
		{name: "cross boundary", row: delegateSnapshot{id: "dlg_1", descriptor: delegatestore.Descriptor{ChildSessionID: "child", TranscriptRef: "project:child"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := activityChildSessionForStable(test.row); err == nil {
				t.Fatalf("malformed row accepted: %#v", test.row)
			}
		})
	}
}

func TestAggregateActivity_CountsWorkUnitsRecursively(t *testing.T) {
	t.Parallel()
	job := func(id, status, outcome string, terminal bool) appwire.JobActivityJob {
		return appwire.JobActivityJob{JobID: id, Status: status, Outcome: outcome, Terminal: terminal}
	}
	// Each delegate entry counts as one work unit in its own right, whatever
	// its Type says: the activity contract is whole-delegate only.
	entries := []appwire.JobActivityEntry{
		{Kind: "shell", Job: new(job("job_running", "running", "", false))},
		{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{
			Outcome: "failed", Terminal: true,
			Child: &appwire.JobActivitySession{Counts: appwire.JobActivityCounts{Active: 1, Failed: 1, Completed: 2, Complete: true}},
		}},
	}
	// Failed is 2: the child's one failure, plus the failed stable delegate
	// itself. Active outranks it in the aggregate, so the verdict is "working".
	got, aggregate := aggregateActivity(entries, appwire.JobActivityBranchState{})
	if got.Active != 2 || got.Failed != 2 || got.Completed != 2 || !got.Complete || aggregate != "working" {
		t.Fatalf("counts=%+v aggregate=%q", got, aggregate)
	}
}

func TestProjectStableLiveActivityTree_RejectsSnapshotAfterBoundedRevisionChurn(t *testing.T) {
	t.Parallel()
	clock := supervision.NewJobActivityClock("root")
	loads := 0
	load := func() (*activitySessionSnapshot, int, int, error) {
		loads++
		clock.NextRevision()
		return &activitySessionSnapshot{SessionID: "root", Ref: "local:root", RootID: "root"}, 0, 0, nil
	}
	if _, err := projectStableLiveActivityTree(clock, "root", load); err == nil {
		t.Fatal("revision churn produced an inconsistent snapshot")
	}
	if loads != 8 {
		t.Fatalf("snapshot loads=%d, want 8", loads)
	}
}

func stableActivitySnapshot(id, ownerSessionID, childSessionID, task string) delegateSnapshot {
	return delegateSnapshot{
		id:        id,
		lifecycle: delegateLifecycleIdle,
		phase:     delegatestore.PhaseIdle,
		resumable: true,
		descriptor: delegatestore.Descriptor{
			ChildSessionID: childSessionID,
			TranscriptRef:  bucketref.RefFor("", childSessionID),
			OwnerSessionID: ownerSessionID,
			Task:           task,
			AgentType:      "general",
			Resumable:      true,
		},
	}
}

var errActivityHistoryUnavailable = &activityTestError{"history unavailable"}

type activityTestError struct{ message string }

func (e *activityTestError) Error() string { return e.message }

// TestSortedStableActivityDelegateIDs covers sortedStableActivityDelegateIDs.
func TestSortedStableActivityDelegateIDs(t *testing.T) {
	t.Parallel()
	records := map[string]delegateSnapshot{
		"dlg_c": {},
		"dlg_a": {},
		"dlg_b": {},
	}
	got := sortedStableActivityDelegateIDs(records)
	if len(got) != 3 || got[0] != "dlg_a" || got[1] != "dlg_b" || got[2] != "dlg_c" {
		t.Fatalf("sortedStableActivityDelegateIDs = %v, want [dlg_a dlg_b dlg_c]", got)
	}
	// Empty map.
	if got := sortedStableActivityDelegateIDs(nil); len(got) != 0 {
		t.Fatalf("empty map: %v", got)
	}
}

// TestSortedActivityChildIDs covers sortedActivityChildIDs.
func TestSortedActivityChildIDs(t *testing.T) {
	t.Parallel()
	children := map[string]*activitySessionSnapshot{
		"child_z": {},
		"child_a": {},
		"child_m": {},
	}
	got := sortedActivityChildIDs(children)
	if len(got) != 3 || got[0] != "child_a" || got[1] != "child_m" || got[2] != "child_z" {
		t.Fatalf("sortedActivityChildIDs = %v, want [child_a child_m child_z]", got)
	}
	// Empty map.
	if got := sortedActivityChildIDs(nil); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
}

// TestCloneActivityVisited covers cloneActivityVisited.
func TestCloneActivityVisited(t *testing.T) {
	t.Parallel()
	visited := map[string]bool{"a": true, "b": false, "c": true}
	clone := cloneActivityVisited(visited)
	if len(clone) != 3 || !clone["a"] || clone["b"] || !clone["c"] {
		t.Fatalf("clone = %v", clone)
	}
	// Mutating clone should not affect original.
	clone["d"] = true
	if visited["d"] {
		t.Fatal("mutating clone affected original")
	}
	// Empty map.
	empty := cloneActivityVisited(nil)
	if len(empty) != 0 {
		t.Fatalf("empty: %v", empty)
	}
}

// TestLiveActivitySessionLabel covers liveActivitySessionLabel including the nil-session guard.
func TestLiveActivitySessionLabel(t *testing.T) {
	t.Parallel()
	// Nil session.
	if got := liveActivitySessionLabel(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	// Real session uses id as label when no name/prompt.
	s := newTestSession(t)
	label := liveActivitySessionLabel(s)
	if label == "" {
		t.Fatal("label should not be empty for a real session")
	}
}

// delegateSnapshotWithPacket builds a delegateSnapshot carrying a terminal
// packet with metadata, exercising the packet-projection branches of
// projectStableActivityDelegate.
func delegateSnapshotWithPacket(id, owner, child, task string, packet *delegatestore.TerminalPacket, outcome *delegatestore.Outcome) delegateSnapshot {
	row := stableActivitySnapshot(id, owner, child, task)
	row.latestPacket = packet
	row.lastOutcome = outcome
	return row
}

func stableDelegateActivitySnapshot(row delegateSnapshot, children map[string]*activitySessionSnapshot, errors map[string]error) activitySessionSnapshot {
	return activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{row.id: row},
		Children:  children,
		Errors:    errors,
	}
}

func TestActivityDelegateOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome string
		want    string
	}{
		{string(delegatestore.OutcomeFailed), "failure"},
		{string(delegatestore.OutcomeExhausted), "failure"},
		{string(delegatestore.OutcomeCompleted), "success"},
		{string(delegatestore.OutcomeCancelled), "neutral"},
		{string(delegatestore.OutcomeStopped), "neutral"},
		{"unknown", ""},
	} {
		if got := activityDelegateOutcome(tc.outcome); got != tc.want {
			t.Errorf("activityDelegateOutcome(%q) = %q, want %q", tc.outcome, got, tc.want)
		}
	}
}

func TestActivityBranchComplete(t *testing.T) {
	t.Parallel()
	if !activityBranchComplete(appwire.JobActivityBranchState{}) {
		t.Error("empty branch should be complete")
	}
	if activityBranchComplete(appwire.JobActivityBranchState{Error: "boom"}) {
		t.Error("branch with error should not be complete")
	}
	if activityBranchComplete(appwire.JobActivityBranchState{Truncated: true}) {
		t.Error("truncated branch should not be complete")
	}
	if activityBranchComplete(appwire.JobActivityBranchState{Continuation: "abc"}) {
		t.Error("branch with continuation should not be complete")
	}
}

func TestActivitySessionLabel(t *testing.T) {
	t.Parallel()
	// Display name from SessionMeta takes priority.
	meta := schema.SessionMeta{ID: "sid", Name: "My Session"}
	if got := activitySessionLabel(meta); got != "My Session" {
		t.Fatalf("label = %q, want display name", got)
	}
	// Falls back to ID when no display name.
	meta = schema.SessionMeta{ID: "sid"}
	if got := activitySessionLabel(meta); got != "sid" {
		t.Fatalf("label = %q, want id", got)
	}
	// Falls back to ID when display name is whitespace.
	meta = schema.SessionMeta{ID: "sid", Name: "  "}
	if got := activitySessionLabel(meta); got != "sid" {
		t.Fatalf("label = %q, want id for whitespace name", got)
	}
	// Empty meta has no label.
	if got := activitySessionLabel(schema.SessionMeta{}); got != "" {
		t.Fatalf("label = %q, want empty", got)
	}
}

func TestSameActivityStateDir(t *testing.T) {
	t.Parallel()
	if !sameActivityStateDir("", "") {
		t.Error("empty == empty should match")
	}
	if sameActivityStateDir("", "/a") {
		t.Error("empty vs non-empty should not match")
	}
	if !sameActivityStateDir("/a/b", "/a/b") {
		t.Error("same path should match")
	}
}

func TestProjectStableActivityDelegate_TerminalPacketMetadata(t *testing.T) {
	t.Parallel()
	// A delegate with a terminal packet carrying valid metadata exercises the
	// usage/worktree extraction paths.
	resumable := false
	valid := true
	metadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		CumulativeUsage: &schema.CumulativeUsage{InputTokens: 200, OutputTokens: 30, TotalTokens: 230},
		Worktree:        &delegateTerminalWorktreeReport{Path: "/wt", Branch: "br", HeadSHA: "abc", Ahead: 2, Dirty: true},
	})
	packet := &delegatestore.TerminalPacket{
		Kind:                   "result",
		Message:                json.RawMessage(`{}`),
		StructuredResult:       json.RawMessage(`{"ok":true}`),
		StructuredResultValid:  &valid,
		StructuredResultReason: "validated",
		Warnings:               []string{"w1"},
		Metadata:               metadata,
	}
	outcome := &delegatestore.Outcome{
		Status:           delegatestore.OutcomeCompleted,
		Reason:           "done",
		EndedAt:          time.Unix(100, 0).UTC(),
		ExhaustionBudget: delegatestore.ExhaustionBudgetTurns,
		ExhaustionLimit:  5,
		Resumable:        &resumable,
	}
	row := delegateSnapshotWithPacket("dlg_1", "root", "child", "inspect", packet, outcome)
	snap := stableDelegateActivitySnapshot(row, map[string]*activitySessionSnapshot{"child": {SessionID: "child", Ref: "local:child"}}, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Outcome != "completed" || delegate.Reason != "done" || !delegate.Terminal {
		t.Fatalf("delegate outcome = %q reason=%q terminal=%v", delegate.Outcome, delegate.Reason, delegate.Terminal)
	}
	if delegate.RunEndedAt != "1970-01-01T00:01:40Z" {
		t.Errorf("RunEndedAt = %q", delegate.RunEndedAt)
	}
	if delegate.ExhaustionBudget != "max_turns" || delegate.ExhaustionLimit != 5 {
		t.Errorf("exhaustion = %q/%d", delegate.ExhaustionBudget, delegate.ExhaustionLimit)
	}
	if delegate.ExhaustionResumable == nil || *delegate.ExhaustionResumable != false {
		t.Errorf("ExhaustionResumable = %v", delegate.ExhaustionResumable)
	}
	if delegate.PacketKind != "result" {
		t.Errorf("PacketKind = %q", delegate.PacketKind)
	}
	if delegate.StructuredValid == nil || !*delegate.StructuredValid {
		t.Errorf("StructuredValid = %v", delegate.StructuredValid)
	}
	if delegate.StructuredReason != "validated" {
		t.Errorf("StructuredReason = %q", delegate.StructuredReason)
	}
	if len(delegate.Warnings) != 1 || delegate.Warnings[0] != "w1" {
		t.Errorf("Warnings = %v", delegate.Warnings)
	}
	if delegate.Usage == nil || delegate.Usage.InputTokens != 200 || delegate.Usage.TotalTokens != 230 {
		t.Errorf("Usage = %+v", delegate.Usage)
	}
	if delegate.Worktree == nil || delegate.Worktree.Path != "/wt" || delegate.Worktree.Branch != "br" || delegate.Worktree.Ahead != 2 || !delegate.Worktree.Dirty {
		t.Errorf("Worktree = %+v", delegate.Worktree)
	}
}

func TestProjectStableActivityDelegate_InvalidMetadata(t *testing.T) {
	t.Parallel()
	packet := &delegatestore.TerminalPacket{
		Kind:     "result",
		Metadata: json.RawMessage(`{not valid json`),
	}
	row := delegateSnapshotWithPacket("dlg_1", "root", "child", "inspect", packet, nil)
	snap := stableDelegateActivitySnapshot(row, nil, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" || !strings.Contains(delegate.Branch.Error, "metadata is invalid") {
		t.Fatalf("expected invalid-metadata branch error, got %q", delegate.Branch.Error)
	}
	if len(delegate.Diagnostics) != 1 || delegate.Diagnostics[0] != "delegate terminal metadata is invalid" {
		t.Errorf("Diagnostics = %v", delegate.Diagnostics)
	}
}

func TestProjectStableActivityDelegate_ChildMismatchErrors(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "inspect")
	// Child loaded with wrong SessionID/Ref.
	snap := stableDelegateActivitySnapshot(row, map[string]*activitySessionSnapshot{"child": {SessionID: "wrong", Ref: "local:wrong"}}, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" || !strings.Contains(delegate.Branch.Error, "child link does not match") {
		t.Fatalf("expected mismatch error, got %q", delegate.Branch.Error)
	}
}

func TestProjectStableActivityDelegate_ChildUnavailable(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "inspect")
	// No Children map entry for "child".
	snap := stableDelegateActivitySnapshot(row, nil, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" || !strings.Contains(delegate.Branch.Error, "unavailable") {
		t.Fatalf("expected unavailable error, got %q", delegate.Branch.Error)
	}
}

func TestProjectStableActivityDelegate_MalformedChildLink(t *testing.T) {
	t.Parallel()
	// ChildSessionID present but TranscriptRef mismatch -> activityChildSessionForStable errors.
	row := delegateSnapshot{
		id:        "dlg_1",
		lifecycle: delegateLifecycleIdle,
		phase:     delegatestore.PhaseIdle,
		descriptor: delegatestore.Descriptor{
			ChildSessionID: "child",
			TranscriptRef:  "local:other",
			OwnerSessionID: "root",
			Task:           "inspect",
		},
	}
	snap := stableDelegateActivitySnapshot(row, nil, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" {
		t.Fatal("expected branch error for malformed child link")
	}
}

func TestProjectStableActivityDelegate_ErrorFromParentSnapshot(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "inspect")
	snap := stableDelegateActivitySnapshot(row, nil, map[string]error{"child": errActivityHistoryUnavailable})
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error != errActivityHistoryUnavailable.Error() {
		t.Fatalf("branch error = %q, want %q", delegate.Branch.Error, errActivityHistoryUnavailable.Error())
	}
}

func TestProjectStableActivityDelegate_OutcomeWithoutEndedAt(t *testing.T) {
	t.Parallel()
	outcome := &delegatestore.Outcome{Status: delegatestore.OutcomeFailed, Reason: "boom"}
	row := delegateSnapshotWithPacket("dlg_1", "root", "child", "inspect", nil, outcome)
	snap := stableDelegateActivitySnapshot(row, map[string]*activitySessionSnapshot{"child": {SessionID: "child", Ref: "local:child"}}, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.RunEndedAt != "" {
		t.Errorf("RunEndedAt = %q, want empty for zero EndedAt", delegate.RunEndedAt)
	}
	if delegate.Outcome != "failed" || !delegate.Terminal {
		t.Errorf("outcome = %q terminal=%v", delegate.Outcome, delegate.Terminal)
	}
}

func TestAppendActivityPath(t *testing.T) {
	t.Parallel()
	got := appendActivityPath([]string{"a", "b"}, "dlg_1")
	if !reflect.DeepEqual(got, []string{"a", "b", "dlg_1"}) {
		t.Fatalf("path = %v", got)
	}
	// Empty delegateID doesn't append.
	got = appendActivityPath([]string{"a"}, "")
	if !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("path = %v, want [a]", got)
	}
	// Nil path + empty id = empty slice.
	got = appendActivityPath(nil, "")
	if len(got) != 0 {
		t.Fatalf("path = %v, want empty", got)
	}
}

func TestAppendActivityBranchError(t *testing.T) {
	t.Parallel()
	var branch appwire.JobActivityBranchState
	appendActivityBranchError(&branch, "first")
	if branch.Error != "first" {
		t.Fatalf("error = %q", branch.Error)
	}
	appendActivityBranchError(&branch, "second")
	if branch.Error != "first; second" {
		t.Fatalf("error = %q, want joined", branch.Error)
	}
	// Empty message is a no-op.
	appendActivityBranchError(&branch, "  ")
	if branch.Error != "first; second" {
		t.Fatalf("error = %q, should be unchanged", branch.Error)
	}
	// First message empty is a no-op.
	var b2 appwire.JobActivityBranchState
	appendActivityBranchError(&b2, "  ")
	if b2.Error != "" {
		t.Fatalf("error = %q, want empty", b2.Error)
	}
}

func TestRecomputeActivitySession(t *testing.T) {
	t.Parallel()
	// nil is a no-op.
	recomputeActivitySession(nil)
	// A session with a delegate child recomputes recursively.
	child := &appwire.JobActivitySession{
		SessionID: "child",
		Entries:   []appwire.JobActivityEntry{{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "j1", Status: "running"})}},
	}
	root := &appwire.JobActivitySession{
		SessionID: "root",
		Entries:   []appwire.JobActivityEntry{{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{Type: "delegate", Child: child}}},
	}
	recomputeActivitySession(root)
	// The delegate (Type="delegate", non-terminal) counts as 1 active work
	// unit, plus the child's 1 active shell job = 2 active total.
	if root.Counts.Active != 2 {
		t.Fatalf("root counts = %+v, want Active=2 (delegate + child)", root.Counts)
	}
	if child.Counts.Active != 1 {
		t.Fatalf("child counts = %+v, want Active=1", child.Counts)
	}
}

func TestProjectActivitySession_CycleDetected(t *testing.T) {
	t.Parallel()
	// Two sessions that point at each other via children create a cycle that
	// the budget's visiting set must catch.
	a := &activitySessionSnapshot{SessionID: "a", Ref: "local:a"}
	b := &activitySessionSnapshot{SessionID: "b", Ref: "local:b"}
	a.Children = map[string]*activitySessionSnapshot{"b": b}
	b.Children = map[string]*activitySessionSnapshot{"a": a}
	// Both have delegates so the projection recurses into children.
	a.Delegates = map[string]delegateSnapshot{"dlg_a": stableActivitySnapshot("dlg_a", "a", "b", "task")}
	b.Delegates = map[string]delegateSnapshot{"dlg_b": stableActivitySnapshot("dlg_b", "b", "a", "task")}
	got := projectActivitySession(*a, newActivityBudget())
	// The cycle should produce a branch error on the second visit.
	// At least the top-level session should have projected.
	if got.SessionID != "a" {
		t.Fatalf("session = %q, want a", got.SessionID)
	}
}

func TestProjectActivitySession_UnsupportedJobType(t *testing.T) {
	t.Parallel()
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "j1", Type: jobstore.JobType("unknown"), OwnerSessionID: "root"}),
	}
	got := projectActivitySession(snap, newActivityBudget())
	if len(got.Entries) != 0 {
		t.Fatalf("entries = %d, want 0 for unsupported type", len(got.Entries))
	}
	if got.Branch.Error == "" || !strings.Contains(got.Branch.Error, "unsupported type") {
		t.Fatalf("branch error = %q, want unsupported type", got.Branch.Error)
	}
}

func TestSnapshotPersistedRevision(t *testing.T) {
	t.Parallel()
	// nil snapshot returns 0.
	if got := activitySnapshotPersistedRevision(nil, "root"); got != 0 {
		t.Fatalf("nil snapshot = %d, want 0", got)
	}
	// Empty snapshot with empty root falls back to session ID.
	snap := &activitySessionSnapshot{SessionID: "root", Revision: 5}
	if got := activitySnapshotPersistedRevision(snap, ""); got != 5 {
		t.Fatalf("revision = %d, want 5", got)
	}
	// Matching root returns max revision across nodes and delegates.
	child := &activitySessionSnapshot{SessionID: "child", Revision: 10}
	snap = &activitySessionSnapshot{
		SessionID: "root", RootID: "root", Revision: 5,
		Delegates: map[string]delegateSnapshot{
			"dlg_1": {id: "dlg_1", revision: 8},
		},
		Children: map[string]*activitySessionSnapshot{"child": child},
	}
	if got := activitySnapshotPersistedRevision(snap, "root"); got != 10 {
		t.Fatalf("revision = %d, want 10", got)
	}
	// Non-matching root node returns delegate revision only.
	snap = &activitySessionSnapshot{
		SessionID: "root", RootID: "other", Revision: 100,
		Delegates: map[string]delegateSnapshot{
			"dlg_1": {id: "dlg_1", revision: 3},
		},
	}
	if got := activitySnapshotPersistedRevision(snap, "root"); got != 3 {
		t.Fatalf("revision = %d, want 3 (delegate only, node root mismatch)", got)
	}
}

func TestActivityFilterSnapshotToDelegate(t *testing.T) {
	t.Parallel()
	base := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root", Revision: 7,
		Jobs:        activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "j1", Type: jobstore.JobShell, OwnerSessionID: "root"}),
		Delegates:   map[string]delegateSnapshot{"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "task")},
		Diagnostics: []string{"diag1"},
	}
	child := &activitySessionSnapshot{SessionID: "child", Ref: "local:child"}
	filtered := activityFilterSnapshotToDelegate(base, "dlg_1", child)
	if len(filtered.Delegates) != 1 || filtered.Delegates["dlg_1"].descriptor.ChildSessionID != "child" {
		t.Fatalf("filtered stable delegates = %+v", filtered.Delegates)
	}
	if counts := filtered.Jobs.Counts(filtered.SessionID); counts.Shell+counts.Unsupported != 0 {
		t.Fatalf("filtered jobs = %+v, want none (filtered to delegate only)", counts)
	}
	if len(filtered.Children) != 1 || filtered.Children["child"] != child {
		t.Fatalf("filtered children = %+v, want the one child", filtered.Children)
	}
	if len(filtered.Diagnostics) != 1 || filtered.Diagnostics[0] != "diag1" {
		t.Fatalf("diagnostics = %v", filtered.Diagnostics)
	}
	if filtered.SessionID != "root" || filtered.Revision != 7 {
		t.Fatalf("filtered identity lost: %+v", filtered)
	}
	// Missing delegateID results in no stable delegates or children.
	filtered2 := activityFilterSnapshotToDelegate(base, "dlg_missing", child)
	if len(filtered2.Delegates) != 0 || len(filtered2.Children) != 0 {
		t.Fatalf("missing delegate should produce empty maps")
	}
}

// TestProjectStableActivityDelegateCarriesNeedsAttention pins the second
// producer of the shared dot's attention input: the activity tree's delegate
// row carries the open run's NeedsAttention fact.
func TestProjectStableActivityDelegateCarriesNeedsAttention(t *testing.T) {
	t.Parallel()
	row := delegateSnapshot{
		id:             "dlg_attention",
		descriptor:     delegatestore.Descriptor{ChildSessionID: "child", Task: "wait for the answer"},
		phase:          delegatestore.PhaseRunning,
		currentRunOpen: true,
		needsAttention: true,
	}
	snap := stableDelegateActivitySnapshot(row, map[string]*activitySessionSnapshot{"child": {SessionID: "child", Ref: "local:child"}}, nil)
	delegate := projectStableActivityDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if !delegate.NeedsAttention {
		t.Fatal("JobActivityDelegate lost the delegate's NeedsAttention")
	}
}

// Retired delegate job rows are kept in the journal and ignored: they are not an
// unsupported type, so they do not leave the branch with a permanent error.
func TestProjectActivitySession_RetiredDelegateRecordsAreNotBranchErrors(t *testing.T) {
	t.Parallel()
	snap := activitySessionSnapshot{SessionID: "root", Ref: "local:root", Jobs: activityJobListFromEvents(t,
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_legacy_delegate", Type: jobstore.JobType(jobstore.DelegateResourceType), OwnerSessionID: "root"},
		jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_legacy_delegate", Status: jobstore.StatusStopped},
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_shell", Type: jobstore.JobShell, OwnerSessionID: "root"},
	)}
	got := projectActivitySession(snap, newActivityBudget())
	if got.Branch.Error != "" {
		t.Fatalf("branch error = %q, want none for a retired delegate record", got.Branch.Error)
	}
	if len(got.Entries) != 1 {
		t.Fatalf("entries = %d, want only the shell job", len(got.Entries))
	}
}

// TestProjectActivitySession_CollapsesUnsupportedTypeErrors pins that a
// session whose journal holds many records this projection cannot render
// reports them once, counted, rather than appending one sentence per record
// to Branch.Error — an unbounded envelope input, and unreadable besides.
func TestProjectActivitySession_CollapsesUnsupportedTypeErrors(t *testing.T) {
	t.Parallel()
	const n = 64
	events := make([]jobstore.Event, 0, n)
	for i := range n {
		events = append(events, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("job_%d", i), Type: jobstore.JobType("unknown"), OwnerSessionID: "root"})
	}
	snap := activitySessionSnapshot{SessionID: "root", Ref: "local:root", Jobs: activityJobListFromEvents(t, events...)}
	got := projectActivitySession(snap, newActivityBudget())
	if c := strings.Count(got.Branch.Error, `job "`); c != 1 {
		t.Fatalf("branch error = %q, want it to name exactly one offender, got %d", got.Branch.Error, c)
	}
	if !strings.Contains(got.Branch.Error, "unsupported type") {
		t.Fatalf("branch error = %q, want it to say unsupported type", got.Branch.Error)
	}
	if want := strconv.Itoa(n); !strings.Contains(got.Branch.Error, want) {
		t.Fatalf("branch error = %q, want the count %s of collapsed records", got.Branch.Error, want)
	}
}

// TestProjectActivitySession_SingleUnsupportedTypeKeepsOriginalWording pins
// that the common one-offender case reads exactly as it always did rather
// than being reworded into the counted form.
func TestProjectActivitySession_SingleUnsupportedTypeKeepsOriginalWording(t *testing.T) {
	t.Parallel()
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "j1", Type: jobstore.JobType("unknown"), OwnerSessionID: "root"}),
	}
	got := projectActivitySession(snap, newActivityBudget())
	want := fmt.Sprintf("job %q has unsupported type %q", "j1", jobstore.JobType("unknown"))
	if got.Branch.Error != want {
		t.Fatalf("branch error = %q, want %q", got.Branch.Error, want)
	}
}

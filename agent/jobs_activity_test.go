package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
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

// TestDelegateStatusInfo_PayloadCapMatchesTheRead pins that the pushed
// delegate status drops the usage and worktree the activity read omits when the
// terminal packet's metadata runs past the payload cap. Without the same gate a
// pushed row carries fields a reconciliation read at the same revision removes,
// so the row flickers.
func TestDelegateStatusInfo_PayloadCapMatchesTheRead(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	metadata, err := json.Marshal(delegateTerminalPacketMetadata{
		Task:            strings.Repeat("t", activityMaxDelegatePayloadBytes),
		CumulativeUsage: &schema.CumulativeUsage{InputTokens: 7, OutputTokens: 9, CacheReadTokens: 1, TotalTokens: 17},
		Worktree:        &delegateTerminalWorktreeReport{Path: "/tmp/wt", Branch: "b", HeadSHA: "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata) <= activityMaxDelegatePayloadBytes {
		t.Fatalf("fixture metadata is %d bytes, want it over the %d-byte cap", len(metadata), activityMaxDelegatePayloadBytes)
	}
	row := stableActivitySnapshot("dlg_1", "root", "child", "brief")
	row.latestPacket = &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: metadata}
	info := delegateFrameStatusInfo(at, "root", row)
	if info.Usage != nil {
		t.Fatalf("pushed Usage = %+v, want it omitted over the %d-byte metadata cap", info.Usage, activityMaxDelegatePayloadBytes)
	}
	if info.Worktree != nil {
		t.Fatalf("pushed Worktree = %+v, want it omitted over the %d-byte metadata cap", info.Worktree, activityMaxDelegatePayloadBytes)
	}
	// A diagnostics status is not the frame, so it keeps them: the cap governs
	// push/read parity, not the detailed-status contract.
	diagnostics := delegateStatusInfoFromSnapshot(at, "root", row)
	if diagnostics.Usage == nil || diagnostics.Worktree == nil {
		t.Fatalf("diagnostics status dropped usage/worktree over the metadata cap")
	}
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{"dlg_1": row},
	}
	delegate := projectActivitySession(snap, newActivityBudget()).Entries[0].Delegate
	if delegate.Usage != nil || delegate.Worktree != nil {
		t.Fatalf("read row carried usage/worktree the push omitted: %+v/%+v", delegate.Usage, delegate.Worktree)
	}
}

// TestTruncateActivityText_DoesNotMaterializeTheInput pins that capping the
// output also bounds the work. Truncating must not allocate proportional to the
// input: the earlier []rune(s) implementation turned a 4 MiB label into a
// ~16 MiB slice to keep 200 runes, defeating the memory bound the cap exists
// for.
func TestTruncateActivityText_DoesNotMaterializeTheInput(t *testing.T) {
	// Not parallel: it measures process-wide allocation.
	input := strings.Repeat("a", activityMaxEncodedBytes) // 4 MiB
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got := activitybound.Truncate(input, activityMaxLabelRunes)
	runtime.ReadMemStats(&after)
	if n := len([]rune(got)); n != activityMaxLabelRunes {
		t.Fatalf("label = %d runes, want %d", n, activityMaxLabelRunes)
	}
	// 64 KiB is far below the input and far above the few hundred bytes the
	// result costs, so it separates "walked the prefix" from "copied it all".
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("allocated %d bytes to cap a %d-byte string at %d runes: truncation materialized the input", allocated, len(input), activityMaxLabelRunes)
	}
}

// TestProjectBoundedActivityTree_CapsOutcomeReasonAndOriginIDs pins that the
// externally sourced delegate fields — an outcome's Reason, a provider's
// OriginToolCallID/OriginItemID — are capped too. An oversized reason is a
// fixed part of any page carrying the delegate, so without a cap the size trim
// discards the renderable child underneath it.
func TestProjectBoundedActivityTree_CapsOutcomeReasonAndOriginIDs(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("\x01", 1<<20)
	child := &activitySessionSnapshot{SessionID: "child", Ref: "local:child"}
	child.Jobs = activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_child", Type: jobstore.JobShell, OwnerSessionID: "child"})
	row := stableActivitySnapshot("dlg_0", "root", "child", "brief")
	row.descriptor.OriginToolCallID = strings.Repeat("t", 4096)
	row.descriptor.OriginItemID = strings.Repeat("i", 4096)
	row.lastOutcome = &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, Reason: huge}
	root := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{"dlg_0": row},
		Children:  map[string]*activitySessionSnapshot{"child": child},
	}

	got, err := projectBoundedActivityTree(root, "root", 0, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > activityMaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), activityMaxEncodedBytes)
	}
	if len(got.Root.Entries) != 1 || got.Root.Entries[0].Delegate == nil {
		t.Fatalf("entries = %+v, want the delegate retained", got.Root.Entries)
	}
	delegate := got.Root.Entries[0].Delegate
	if delegate.Child == nil || len(delegate.Child.Entries) != 1 {
		t.Fatalf("delegate child = %+v, want the renderable child retained under an oversized reason", delegate.Child)
	}
	if !strings.HasSuffix(delegate.Reason, "…") {
		t.Fatalf("Reason (%d bytes) was not capped", len(delegate.Reason))
	}
	if !strings.HasSuffix(delegate.OriginToolCallID, "…") || !strings.HasSuffix(delegate.OriginItemID, "…") {
		t.Fatalf("origin IDs not capped: toolCall=%d item=%d", len(delegate.OriginToolCallID), len(delegate.OriginItemID))
	}
}

// TestProjectBoundedActivityTree_BoundsMaxDepthAncestorChain pins the depth
// awareness of the caps. A continuation page's fixed parts are its whole
// ancestor chain (up to activityMaxContinuationPathLength sessions), and
// per-field rune caps do not bound their sum — the more so because JSON encodes
// a control rune as six bytes. A deepest-possible chain of control-character
// prose must still fit, with no entry to drop.
func TestProjectBoundedActivityTree_BoundsMaxDepthAncestorChain(t *testing.T) {
	t.Parallel()
	const levels = activityMaxContinuationPathLength
	prose := strings.Repeat("\x01", activityMaxDelegateProseRunes)
	warnings := make([]string, activityMaxDelegateWarnings)
	for i := range warnings {
		warnings[i] = strings.Repeat("\x01", activityMaxDelegateWarningRunes)
	}
	leaf := &activitySessionSnapshot{SessionID: fmt.Sprintf("s%d", levels), Ref: fmt.Sprintf("local:s%d", levels)}
	node := leaf
	for i := levels - 1; i >= 0; i-- {
		ownerID := fmt.Sprintf("s%d", i)
		childID := node.SessionID
		row := stableActivitySnapshot(fmt.Sprintf("dlg_%d", i), ownerID, childID, prose)
		row.descriptor.Description = prose
		row.notResumableReason = prose
		row.lastOutcome = &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, Reason: prose}
		row.latestPacket = &delegatestore.TerminalPacket{
			Message:                json.RawMessage(`"` + strings.Repeat("m", activityMaxDelegatePayloadBytes) + `"`),
			StructuredResult:       json.RawMessage(`"` + strings.Repeat("s", activityMaxDelegatePayloadBytes) + `"`),
			StructuredResultReason: prose,
			Warnings:               warnings,
		}
		node = &activitySessionSnapshot{
			SessionID: ownerID, Ref: "local:" + ownerID, RootID: "root",
			Delegates: map[string]delegateSnapshot{row.id: row},
			Children:  map[string]*activitySessionSnapshot{childID: node},
		}
	}

	got, err := projectBoundedActivityTree(*node, "root", -levels, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > activityMaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), activityMaxEncodedBytes)
	}
	if got.Root.Branch.Error != "" {
		t.Fatalf("branch error = %q, want none: the ancestor chain was shrunk to fit", got.Root.Branch.Error)
	}
	// Every ancestor must still be present: bounding the fixed content is only
	// worth doing if it keeps the page from sacrificing the chain (and with it
	// the path to the target) to make room.
	session := &got.Root
	for level := range levels {
		if session.Branch.Truncated {
			t.Fatalf("level %d was trimmed; the ancestor content should have been shrunk first", level)
		}
		if len(session.Entries) != 1 || session.Entries[0].Delegate == nil || session.Entries[0].Delegate.Child == nil {
			t.Fatalf("level %d lost its delegate: entries = %+v", level, session.Entries)
		}
		session = session.Entries[0].Delegate.Child
	}
}

// TestProjectBoundedActivityTree_CapsTheSessionLabel pins the fix for an
// envelope whose own label alone exceeds the limit. A session with no
// generated name labels itself with its OriginalPrompt verbatim, so a pasted
// multi-megabyte prompt used to make every page reporting that session — its
// own and any continuation carrying it as an ancestor — go out over
// activityMaxEncodedBytes with no entry left to drop. The label is capped at
// projection time instead, and the page fits.
func TestProjectBoundedActivityTree_CapsTheSessionLabel(t *testing.T) {
	t.Parallel()
	prompt := strings.Repeat("p", 4<<20) // a 4MB OriginalPrompt
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Label: prompt,
	}
	got, err := projectBoundedActivityTree(snap, "root", 0, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > activityMaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), activityMaxEncodedBytes)
	}
	if got.Root.Branch.Error != "" {
		t.Fatalf("branch error = %q, want none: the label is capped, not reported as unfittable", got.Root.Branch.Error)
	}
	if n := len([]rune(got.Root.Label)); n > activityMaxLabelRunes {
		t.Fatalf("label = %d runes, want at most %d", n, activityMaxLabelRunes)
	}
	if !strings.HasSuffix(got.Root.Label, "…") {
		t.Fatalf("label %q does not say it was cut", got.Root.Label)
	}
}

// TestProjectActivitySession_CapsDelegateProse pins that a delegate's
// unbounded prose fields — its Mandate/Task and Description — are capped at
// projection time. They sit on every delegate in the ancestor chain a
// continuation page carries, so an unbounded brief is a fixed part of the
// envelope that trimming entries cannot shrink.
func TestProjectActivitySession_CapsDelegateProse(t *testing.T) {
	t.Parallel()
	prose := strings.Repeat("t", 3*activityMaxDelegateProseRunes)
	row := stableActivitySnapshot("dlg_1", "root", "child", prose)
	row.descriptor.Description = prose
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{"dlg_1": row},
	}
	got := projectActivitySession(snap, newActivityBudget())
	if len(got.Entries) != 1 || got.Entries[0].Delegate == nil {
		t.Fatalf("entries = %+v, want one delegate", got.Entries)
	}
	delegate := got.Entries[0].Delegate
	for name, value := range map[string]string{
		"Mandate":     delegate.Mandate,
		"Task":        delegate.Task,
		"Description": delegate.Description,
	} {
		if n := len([]rune(value)); n > activityMaxDelegateProseRunes {
			t.Fatalf("delegate %s = %d runes, want at most %d", name, n, activityMaxDelegateProseRunes)
		}
		if !strings.HasSuffix(value, "…") {
			t.Fatalf("delegate %s does not say it was cut", name)
		}
	}
}

// TestMarkActivityEnvelopeTooLarge_WithdrawsTheContinuation pins the shape of
// the report for a page whose own fixed parts exceed the limit: the
// continuation is withdrawn (a token would re-produce this same page forever)
// and the error names the response's own size rather than blaming an entry.
func TestMarkActivityEnvelopeTooLarge_WithdrawsTheContinuation(t *testing.T) {
	t.Parallel()
	session := appwire.JobActivitySession{SessionID: "root"}
	session.Branch.Truncated = true
	session.Branch.Continuation = "stale-token"
	markActivityEnvelopeTooLarge(&session, activityMaxEncodedBytes+1)
	if session.Branch.Continuation != "" {
		t.Fatalf("continuation %q survived a page that can render nothing", session.Branch.Continuation)
	}
	if !strings.Contains(session.Branch.Error, "no entries rendered") {
		t.Fatalf("branch error = %q, want it to report the response's own size", session.Branch.Error)
	}
	if want := strconv.Itoa(activityMaxEncodedBytes + 1); !strings.Contains(session.Branch.Error, want) {
		t.Fatalf("branch error = %q, want the measured size %s in it", session.Branch.Error, want)
	}
	if strings.Contains(session.Branch.Error, "job") {
		t.Fatalf("branch error = %q mentions an entry, want it to blame the envelope", session.Branch.Error)
	}
}

// TestTruncateActivityText_IsRuneSafe pins the two multi-byte cases the byte
// fast path alone gets wrong: a string whose byte length exceeds the cap while
// its rune count does not (which used to slice past len(runes) and panic), and
// one that genuinely needs cutting (which must land on a rune boundary).
func TestTruncateActivityText_IsRuneSafe(t *testing.T) {
	t.Parallel()
	// 150 runes, 300 bytes: over the 200-byte fast path, under the 200-rune cap.
	withinRunes := strings.Repeat("é", 150)
	if got := activitybound.Truncate(withinRunes, activityMaxLabelRunes); got != withinRunes {
		t.Fatalf("150-rune string was altered to %q", got)
	}

	long := strings.Repeat("é", activityMaxLabelRunes+50)
	got := activitybound.Truncate(long, activityMaxLabelRunes)
	if !utf8.ValidString(got) {
		t.Fatalf("truncation split a multi-byte rune: %q", got)
	}
	if n := len([]rune(got)); n != activityMaxLabelRunes {
		t.Fatalf("truncated to %d runes, want %d", n, activityMaxLabelRunes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated value %q does not say it was cut", got)
	}
}

// TestProjectActivitySession_CapsDelegatePayloads pins that the remaining
// free-form delegate fields — the raw terminal-packet payloads and the
// warnings list — are bounded too. They are fixed parts of a continuation
// page's ancestor chain, so an oversized one cannot be trimmed away, and a raw
// payload is dropped rather than sliced so the wire never carries invalid JSON.
func TestProjectActivitySession_CapsDelegatePayloads(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "brief")
	warnings := make([]string, activityMaxDelegateWarnings+4)
	for i := range warnings {
		warnings[i] = strings.Repeat("w", activityMaxDelegateWarningRunes*2)
	}
	row.latestPacket = &delegatestore.TerminalPacket{
		Message:                json.RawMessage(`"` + strings.Repeat("m", activityMaxDelegatePayloadBytes) + `"`),
		StructuredResult:       json.RawMessage(`"` + strings.Repeat("s", activityMaxDelegatePayloadBytes) + `"`),
		StructuredResultReason: strings.Repeat("r", activityMaxDelegateProseRunes*2),
		Warnings:               warnings,
	}
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{"dlg_1": row},
	}
	got := projectActivitySession(snap, newActivityBudget())
	delegate := got.Entries[0].Delegate
	if delegate.Message != nil {
		t.Fatalf("Message = %d bytes, want it omitted over the %d-byte cap", len(delegate.Message), activityMaxDelegatePayloadBytes)
	}
	if delegate.StructuredResult != nil {
		t.Fatalf("StructuredResult = %d bytes, want it omitted over the %d-byte cap", len(delegate.StructuredResult), activityMaxDelegatePayloadBytes)
	}
	if n := len([]rune(delegate.StructuredReason)); n > activityMaxDelegateProseRunes {
		t.Fatalf("StructuredReason = %d runes, want at most %d", n, activityMaxDelegateProseRunes)
	}
	if len(delegate.Warnings) != activityMaxDelegateWarnings+1 {
		t.Fatalf("Warnings = %d entries, want %d plus the omission note", len(delegate.Warnings), activityMaxDelegateWarnings)
	}
	if last := delegate.Warnings[len(delegate.Warnings)-1]; !strings.Contains(last, "more warnings omitted") {
		t.Fatalf("last warning = %q, want it to note the omitted ones", last)
	}
	found := false
	for _, diagnostic := range delegate.Diagnostics {
		if strings.Contains(diagnostic, "payload omitted") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics %q, want one naming the omitted payload", delegate.Diagnostics)
	}
}

// TestProjectActivitySession_BoundsTheCollapsedOffenderIdentifier pins that
// the counted unsupported-type error cannot itself become fixed envelope
// content: the offender's ID and type are capped like every other projection
// string.
func TestProjectActivitySession_BoundsTheCollapsedOffenderIdentifier(t *testing.T) {
	t.Parallel()
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: strings.Repeat("j", 4<<10), Type: jobstore.JobType("unknown"), OwnerSessionID: "root"}),
	}
	got := projectActivitySession(snap, newActivityBudget())
	if !strings.Contains(got.Branch.Error, "…") {
		t.Fatalf("branch error = %q, want the offender identifier capped", got.Branch.Error)
	}
	if len(got.Branch.Error) > 4*activityMaxLabelRunes {
		t.Fatalf("branch error is %d bytes, want it bounded by the identifier caps", len(got.Branch.Error))
	}
}

// TestProjectBoundedActivityTree_BoundsPacketPayloadsOnContinuationAncestors
// pins the ancestor-chain half of the payload caps. A continuation page carries
// its ancestor chain's delegates as fixed parts it cannot trim, so a page whose
// every ancestor bears an oversized terminal packet must still fit once those
// payloads are bounded.
func TestProjectBoundedActivityTree_BoundsPacketPayloadsOnContinuationAncestors(t *testing.T) {
	t.Parallel()
	const depth = 4
	oversized := activityMaxDelegatePayloadBytes * 4
	leaf := &activitySessionSnapshot{SessionID: "s3", Ref: "local:s3"}
	node := leaf
	for i := depth - 1; i >= 0; i-- {
		ownerID := fmt.Sprintf("s%d", i)
		childID := node.SessionID
		row := stableActivitySnapshot(fmt.Sprintf("dlg_%d", i), ownerID, childID, "brief")
		row.latestPacket = &delegatestore.TerminalPacket{
			Message:                json.RawMessage(`"` + strings.Repeat("m", oversized) + `"`),
			StructuredResult:       json.RawMessage(`"` + strings.Repeat("s", oversized) + `"`),
			StructuredResultReason: strings.Repeat("r", activityMaxDelegateProseRunes*4),
			Warnings:               []string{strings.Repeat("w", activityMaxDelegateWarningRunes*4)},
		}
		node = &activitySessionSnapshot{
			SessionID: ownerID, Ref: "local:" + ownerID, RootID: "root",
			Delegates: map[string]delegateSnapshot{row.id: row},
			Children:  map[string]*activitySessionSnapshot{childID: node},
		}
	}

	// startDepth = -depth is exactly how a continuation to the leaf is loaded:
	// every session above it is an ancestor the page cannot drop.
	got, err := projectBoundedActivityTree(*node, "root", -depth, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > activityMaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), activityMaxEncodedBytes)
	}
	session := &got.Root
	for i := range depth {
		if len(session.Entries) != 1 || session.Entries[0].Delegate == nil {
			t.Fatalf("ancestor %d has entries %+v, want one delegate", i, session.Entries)
		}
		delegate := session.Entries[0].Delegate
		if delegate.Message != nil || delegate.StructuredResult != nil {
			t.Fatalf("ancestor %d kept an oversized payload: message=%d result=%d", i, len(delegate.Message), len(delegate.StructuredResult))
		}
		if n := len([]rune(delegate.StructuredReason)); n > activityMaxDelegateProseRunes {
			t.Fatalf("ancestor %d StructuredReason = %d runes, want at most %d", i, n, activityMaxDelegateProseRunes)
		}
		if n := len(delegate.Warnings); n > activityMaxDelegateWarnings+1 {
			t.Fatalf("ancestor %d warnings = %d, want at most %d plus the note", i, n, activityMaxDelegateWarnings)
		}
		if delegate.Child == nil {
			t.Fatalf("ancestor %d has no child to descend into", i)
		}
		session = delegate.Child
	}
}

func TestProjectActivitySession_TruncatesStableRowsWithScopedContinuation(t *testing.T) {
	t.Parallel()
	delegates := make(map[string]delegateSnapshot, activityMaxWorkUnits+1)
	for i := range activityMaxWorkUnits + 1 {
		id := "dlg_" + strings.Repeat("x", i%3) + time.Unix(int64(i+1), 0).UTC().Format("150405")
		delegates[id] = stableActivitySnapshot(id, "root", "child_"+id, "task")
	}
	snap := activitySessionSnapshot{SessionID: "root", Ref: "local:root", RootID: "root", Delegates: delegates}
	tree, err := projectBoundedActivityTree(snap, "root", 0, 0, 1, time.Unix(1, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Root.Branch.Truncated || tree.Root.Branch.Continuation == "" {
		t.Fatalf("branch=%+v", tree.Root.Branch)
	}
	if _, err := decodeActivityContinuation(tree.Root.Branch.Continuation, "other-root"); err == nil {
		t.Fatal("continuation accepted for another root")
	}
}

// TestProjectStableActivityDelegate_DepthTruncated asserts the shape the
// depth bound reports: truncated, no continuation, and a diagnostic naming the
// session to request. A token here would name that child as a fresh root at
// position 0 — the page a direct request returns — while claiming generations
// this page never loaded the child's journals to read.
func TestProjectStableActivityDelegate_DepthTruncated(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "inspect")
	snap := activitySessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]delegateSnapshot{"dlg_1": row},
		// Nothing under the bound is loaded, so there is no child entry.
		Children: map[string]*activitySessionSnapshot{},
	}
	budget := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0)
	// maxDepth is 32; depth 32 is the bound.
	delegate := projectStableActivityDelegate(snap, row, budget, 32, nil, 0)
	if !delegate.Branch.Truncated {
		t.Fatalf("expected a truncated branch, got %+v", delegate.Branch)
	}
	if delegate.Branch.Continuation != "" {
		t.Fatalf("branch offers a continuation (%q); the bound reports the session to request instead", delegate.Branch.Continuation)
	}
	if delegate.Branch.Error != "" {
		t.Fatalf("branch error = %q, want none: the bound is not a failure", delegate.Branch.Error)
	}
	if len(delegate.Diagnostics) != 1 || !strings.Contains(delegate.Diagnostics[0], `"child"`) {
		t.Fatalf("diagnostics = %q, want one naming the child session to request", delegate.Diagnostics)
	}
}

func TestActivityConsumeWorkUnit(t *testing.T) {
	t.Parallel()
	// Unbounded budget always allows.
	budget := newActivityBudget()
	if !activityConsumeWorkUnit(budget, 1) {
		t.Error("unbounded budget should allow work")
	}
	// Bounded budget at limit refuses.
	bounded := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0)
	bounded.usedWork = bounded.maxWorkUnits
	if activityConsumeWorkUnit(bounded, 1) {
		t.Error("budget at limit should refuse")
	}
	// Negative units clamp to 0.
	bounded2 := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0)
	if !activityConsumeWorkUnit(bounded2, -5) {
		t.Error("negative units should clamp and succeed")
	}
}

// TestNewActivityBudget covers newActivityBudget.
func TestNewActivityBudget(t *testing.T) {
	t.Parallel()
	b := newActivityBudget()
	if b == nil || b.visiting == nil {
		t.Fatal("newActivityBudget should return non-nil with initialized visiting map")
	}
}

// TestNewBoundedActivityBudget covers newBoundedActivityBudget.
func TestNewBoundedActivityBudget(t *testing.T) {
	t.Parallel()
	now := time.Unix(5000, 0)
	b := newBoundedActivityBudget("root", now, 17)
	if b == nil || !b.bounded || b.rootID != "root" || b.maxWorkUnits != activityMaxWorkUnits || b.maxDepth != activityMaxNewDepth || b.revision != 17 {
		t.Fatalf("bounded budget = %+v", b)
	}
	if !b.now.Equal(now) {
		t.Fatalf("now = %v, want %v", b.now, now)
	}
}

// Issue #5012: a nested delegate's OwnerSessionID names the physical root that
// admitted its runtime, while the session that ran its create is
// VisibleSessionID. The live and historical jobs-activity rosters must
// attribute the row to the creator, as job_list/job_status already do, not to
// the root.

func delegateCreatedBySession(delegateID, parentID, ownerSessionID, visibleSessionID, childSessionID string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   childSessionID,
			TranscriptRef:    bucketref.RefFor("", childSessionID),
			ParentDelegateID: parentID,
			OwnerSessionID:   ownerSessionID,
			VisibleSessionID: visibleSessionID,
			Task:             "creator/owner distinction",
			AgentType:        "general",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}},
	}
}

func attachLiveDelegateController(t *testing.T, s *Session) *delegateTreeController {
	t.Helper()
	controller, _ := newDelegateControllerTestHarness(t, 10, 10)
	controller.rootRuntime = s
	s.delegateController = controller
	return controller
}

func appendLiveDelegateEvents(controller *delegateTreeController, events ...delegatestore.Event) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	_, err := controller.appendLocked(events...)
	return err
}

func nestedCreatorDelegates(rootID, middleID, leafID string) (delegatestore.Descriptor, delegatestore.Descriptor) {
	middle := pastStableDescriptor(rootID, middleID, "middle task")
	leaf := pastStableDescriptor(rootID, leafID, "leaf task")
	leaf.ParentDelegateID = "dlg_" + strings.TrimPrefix(middleID, "child")
	leaf.VisibleSessionID = middleID
	return middle, leaf
}

func seedNestedCreatorJournals(t *testing.T, stateDir, rootID, middleID, leafID string, started time.Time) {
	t.Helper()
	middle, leaf := nestedCreatorDelegates(rootID, middleID, leafID)
	writePastDelegates(t, stateDir, rootID, middle, leaf)
	s1cov_writeJobLog(t, stateDir, rootID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root", Type: jobstore.JobShell,
		OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
	})
	s1cov_writeJobLog(t, stateDir, leafID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_leaf", Type: jobstore.JobShell,
		OwnerSessionID: leafID, VisibleToSession: leafID, StartedAt: &started,
	})
	savePastActivityMeta(t, stateDir, rootID, "Root")
	savePastActivityMetaWithTreeRevision(t, stateDir, middleID, "Middle", rootID, 0)
	savePastActivityMetaWithTreeRevision(t, stateDir, leafID, "Leaf", rootID, 0)
}

func TestLiveActivityBaseAttributesNestedDelegateToCreator(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	controller := attachLiveDelegateController(t, s)
	rootID := s.ID()

	err := appendLiveDelegateEvents(controller,
		delegateCreatedBySession("dlg_middle", "", rootID, rootID, "child-middle"),
		delegateCreatedBySession("dlg_leaf", "dlg_middle", rootID, "child-middle", "child-leaf"),
	)
	if err != nil {
		t.Fatalf("seed delegates: %v", err)
	}

	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("loadLiveActivityBase: %v", err)
	}
	if _, ok := base.snapshot.Delegates["dlg_middle"]; !ok {
		t.Fatalf("root roster = %v, want the delegate it created", delegateIDs(base.snapshot.Delegates))
	}
	if _, ok := base.snapshot.Delegates["dlg_leaf"]; ok {
		t.Fatalf("root roster = %v, want the nested delegate attributed to its creator, not the physical owner",
			delegateIDs(base.snapshot.Delegates))
	}
}

func TestHistoricalDelegateRosterAttributesNestedDelegateToCreator(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "creatorroot"
	middle := pastStableDescriptor(rootID, "childmiddle", "middle")
	leaf := pastStableDescriptor(rootID, "childleaf", "leaf")
	// The leaf hangs off the middle delegate and was created by the middle
	// delegate's session; only the physical owner is the root.
	leaf.ParentDelegateID = "dlg_middle"
	leaf.VisibleSessionID = "childmiddle"
	writePastDelegates(t, stateDir, rootID, middle, leaf)

	cache := newHistoricalActivityCache(context.Background(), "")
	rootRows, _, _, err := loadHistoricalStableActivity(cache, stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("loadHistoricalStableActivity(root): %v", err)
	}
	if _, ok := rootRows["dlg_middle"]; !ok {
		t.Fatalf("root roster = %v, want the delegate it created", delegateIDs(rootRows))
	}
	if _, ok := rootRows["dlg_leaf"]; ok {
		t.Fatalf("root roster = %v, want the nested delegate attributed to its creator", delegateIDs(rootRows))
	}

	creatorRows, _, _, err := loadHistoricalStableActivity(cache, stateDir, rootID, "childmiddle")
	if err != nil {
		t.Fatalf("loadHistoricalStableActivity(creator): %v", err)
	}
	if _, ok := creatorRows["dlg_leaf"]; !ok {
		t.Fatalf("creator roster = %v, want the delegate it created", delegateIDs(creatorRows))
	}
	if len(creatorRows) != 1 {
		t.Fatalf("creator roster = %v, want exactly its own child", delegateIDs(creatorRows))
	}
}

// Issue #5643: after #5012 the root roster holds only the rows the root
// created, so an intermediate delegate session whose jobs journal is missing
// or unreadable used to take its nested delegates with it. Their rows are
// still in the shared root journal, attributed to that creator, and the tree
// must keep rendering them under the degraded child.
func TestHistoricalActivityTreeKeepsNestedDelegatesWhenCreatorSessionUnavailable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		makeUnavailable func(t *testing.T, stateDir, sessionID string)
		recover         func(t *testing.T, stateDir, sessionID string)
	}{
		{
			name:            "missing jobs journal",
			makeUnavailable: func(*testing.T, string, string) {},
			recover: func(t *testing.T, stateDir, sessionID string) {
				t.Helper()
				started := time.Unix(9_001, 0).UTC()
				s1cov_writeJobLog(t, stateDir, sessionID, jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: started, JobID: "job_middle", Type: jobstore.JobShell,
					OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &started,
				})
			},
		},
		{
			name: "unreadable jobs journal",
			makeUnavailable: func(t *testing.T, stateDir, sessionID string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs.jsonl"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			recover: func(t *testing.T, stateDir, sessionID string) {
				t.Helper()
				if err := os.Remove(filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs.jsonl")); err != nil {
					t.Fatal(err)
				}
				started := time.Unix(9_002, 0).UTC()
				s1cov_writeJobLog(t, stateDir, sessionID, jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: started, JobID: "job_middle", Type: jobstore.JobShell,
					OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &started,
				})
			},
		},
		{
			name: "missing session meta",
			makeUnavailable: func(t *testing.T, stateDir, sessionID string) {
				t.Helper()
				if err := os.Remove(schema.SessionMetaPath(stateDir, sessionID)); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			rootID := "unreadablecreatorroot"
			middleID := "childmiddleunreadable"
			leafID := "childleafreadable"
			seedNestedCreatorJournals(t, stateDir, rootID, middleID, leafID, time.Unix(9_000, 0).UTC())
			// The middle session exists (meta and transcript) but its own jobs
			// journal does not load. Its nested delegate row still lives in the
			// root journal.
			tc.makeUnavailable(t, stateDir, middleID)

			tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
			if err != nil {
				t.Fatalf("LoadSessionJobActivityTree: %v", err)
			}
			middleDelegate := pastFindDelegate(t, tree.Root, middleID)
			if middleDelegate.Child == nil {
				t.Fatal("middle delegate child is absent: the nested delegate rows attributed to its creator were dropped with the unreadable session (#5643)")
			}
			diagnosed := false
			for _, diagnostic := range middleDelegate.Child.Diagnostics {
				if strings.Contains(diagnostic, middleID) {
					diagnosed = true
				}
			}
			if !diagnosed {
				t.Fatalf("degraded child diagnostics = %q, want one naming the unreadable session", middleDelegate.Child.Diagnostics)
			}
			if middleDelegate.Child.Branch.Error == "" {
				t.Fatal("degraded child branch error is empty; aggregation would report the job counts complete")
			}
			if middleDelegate.Child.Counts.Complete {
				t.Fatalf("degraded child counts = %+v, want Complete false", middleDelegate.Child.Counts)
			}

			leafDelegate := pastFindDelegate(t, *middleDelegate.Child, leafID)
			if leafDelegate.Child == nil {
				t.Fatal("nested leaf delegate has no child session, want the readable leaf session loaded beneath the degraded branch")
			}
			foundJob := false
			for _, entry := range leafDelegate.Child.Entries {
				if entry.Job != nil && entry.Job.JobID == "job_leaf" {
					foundJob = true
				}
			}
			if !foundJob {
				t.Fatalf("nested leaf entries = %+v, want job %q", leafDelegate.Child.Entries, "job_leaf")
			}
			if tc.recover == nil {
				return
			}
			tc.recover(t, stateDir, middleID)
			tree, err = LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
			if err != nil {
				t.Fatalf("LoadSessionJobActivityTree after recovery: %v", err)
			}
			recovered := pastFindDelegate(t, tree.Root, middleID)
			if recovered.Child == nil {
				t.Fatal("recovered child is absent")
			}
			if recovered.Child.Branch.Error != "" || !recovered.Child.Counts.Complete {
				t.Fatalf("recovered child branch = %q counts = %+v, want no error and Complete true", recovered.Child.Branch.Error, recovered.Child.Counts)
			}
		})
	}
}

// A live root seeds the delegate-journal root from its own resolved root
// before visiting children. Without that seed, a first historical child whose
// own meta is missing falls back to its own session ID, scans a nonexistent
// per-child journal, and hides the nested delegates the shared journal
// attributes to it.
func TestLiveActivityTreeKeepsNestedDelegatesWhenFirstHistoricalChildMetaMissing(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)
	rootID := s.ID()
	middleID := "childlivemiddle"
	leafID := "childliveleaf"
	middleDelegateID := "dlg_" + strings.TrimPrefix(middleID, "child")
	leafDelegateID := "dlg_" + strings.TrimPrefix(leafID, "child")
	middle, leaf := nestedCreatorDelegates(rootID, middleID, leafID)
	writePastDelegates(t, stateDir, rootID, middle, leaf)

	started := time.Unix(9_100, 0).UTC()
	s1cov_writeJobLog(t, stateDir, leafID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_live_leaf", Type: jobstore.JobShell,
		OwnerSessionID: leafID, VisibleToSession: leafID, StartedAt: &started,
	})
	savePastActivityMetaWithTreeRevision(t, stateDir, leafID, "Leaf", rootID, 0)

	controller := attachLiveDelegateController(t, s)
	err := appendLiveDelegateEvents(controller,
		delegateCreatedBySession(middleDelegateID, "", rootID, rootID, middleID),
	)
	if err != nil {
		t.Fatalf("seed live delegate: %v", err)
	}

	rootLoc := activitySessionLocator{live: s, stateDir: stateDir, sessionID: rootID}
	snapshot, _, _, err := loadActivitySnapshotForParams(context.Background(), rootLoc, appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("loadActivitySnapshotForParams: %v", err)
	}
	middleRow, ok := snapshot.Delegates[middleDelegateID]
	if !ok {
		t.Fatalf("live root roster = %v, want the row it created", delegateIDs(snapshot.Delegates))
	}
	childID, err := activityChildSessionForStable(middleRow)
	if err != nil {
		t.Fatalf("middle child link: %v", err)
	}
	child := snapshot.Children[childID]
	if child == nil {
		t.Fatal("first historical child is absent: its nested delegates from the shared journal were hidden (#5643)")
	}
	if _, ok := child.Delegates[leafDelegateID]; !ok {
		t.Fatalf("degraded child delegates = %v, want the nested delegate row", delegateIDs(child.Delegates))
	}
	leafChild := child.Children[leafID]
	if leafChild == nil {
		t.Fatal("nested leaf session did not load under the degraded child")
	}
	found := false
	for record := range leafChild.Jobs.Records(leafID, jobstore.Shell, 0) {
		if record != nil && record.JobID == "job_live_leaf" {
			found = true
		}
	}
	if !found {
		t.Fatalf("nested leaf jobs = %+v, want job %q", leafChild.Jobs, "job_live_leaf")
	}
}

// A continuation minted while a degraded child's jobs journal was unreadable
// must be refused once that journal reads: its ResumeIndex was counted over
// an empty job list, and the recovered journal can renumber the delegate
// entries the page did render. The unreadable condition travels in the token
// for exactly the reason JobsAbsent does.
func TestHistoricalActivityContinuationRejectsPositionAfterJobsJournalRecovers(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "continuationdegraderoot"
	middleID := "childcontinuationdegraded"
	leafID := "childcontinuationleaf"
	started := time.Unix(9_001, 0).UTC()
	seedNestedCreatorJournals(t, stateDir, rootID, middleID, leafID, started)

	journalPath := filepath.Join(jobmgr.JobsDir(stateDir, middleID), "jobs.jsonl")
	if err := os.MkdirAll(journalPath, 0o755); err != nil {
		t.Fatal(err)
	}
	params := appwire.JobsListParams{Continuation: encodeActivityContinuation(activityContinuation{
		Version:        activityContinuationVersion,
		RootID:         rootID,
		SessionID:      middleID,
		Path:           []string{"dlg_" + strings.TrimPrefix(middleID, "child")},
		JobsUnreadable: true,
	})}
	rootLoc := activitySessionLocator{stateDir: stateDir, sessionID: rootID}

	degraded, _, _, err := loadActivitySnapshotForParams(context.Background(), rootLoc, params)
	if err != nil {
		t.Fatalf("continuation while the child journal is unreadable: %v", err)
	}
	target := degraded.Children[middleID]
	if target == nil {
		t.Fatalf("degraded target %q is absent from the resumed page", middleID)
	}
	if jobs := target.Jobs.Counts(middleID); jobs.Shell+jobs.Unsupported != 0 || !target.JobsJournalUnreadable {
		t.Fatalf("degraded target jobs=%+v unreadable=%t, want an empty job list marked unreadable", jobs, target.JobsJournalUnreadable)
	}
	if _, ok := target.Delegates["dlg_"+strings.TrimPrefix(leafID, "child")]; !ok {
		t.Fatalf("degraded target delegates = %v, want the nested delegate row", delegateIDs(target.Delegates))
	}

	if err := os.RemoveAll(journalPath); err != nil {
		t.Fatal(err)
	}
	s1cov_writeJobLog(t, stateDir, middleID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_middle", Type: jobstore.JobShell,
		OwnerSessionID: middleID, VisibleToSession: middleID, StartedAt: &started,
	})
	if _, _, _, err := loadActivitySnapshotForParams(context.Background(), rootLoc, params); err == nil {
		t.Fatal("expected the continuation to be rejected after the jobs journal became readable")
	}
}

// Both mint sites must carry the degraded session's unreadable condition, or
// a continuation the service itself hands out is refused on its first resume
// with "the underlying journal changed" while the journal is still unreadable.
func TestActivityContinuationMintsCarryJobsUnreadable(t *testing.T) {
	t.Parallel()
	own := activitySessionEpochs{jobsUnreadable: true}

	var marked appwire.JobActivitySession
	markActivitySessionTruncated(&marked, newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0), "child", nil, 0, own)
	assertJobsUnreadableContinuation(t, "markActivitySessionTruncated", marked.Branch.Continuation)

	trimmed := appwire.JobActivitySession{SessionID: "child"}
	mintActivityTrimContinuation(activityTrimmedEntry{session: &trimmed}, "root", 0, map[string]activitySessionEpochs{"child": own}, 0)
	assertJobsUnreadableContinuation(t, "mintActivityTrimContinuation", trimmed.Branch.Continuation)
}

func assertJobsUnreadableContinuation(t *testing.T, name, token string) {
	t.Helper()
	if token == "" {
		t.Fatalf("%s minted no continuation", name)
	}
	cont, err := decodeActivityContinuation(token, "root")
	if err != nil {
		t.Fatalf("%s continuation decode: %v", name, err)
	}
	if !cont.JobsUnreadable {
		t.Fatalf("%s continuation JobsUnreadable = false, want the degraded target's true", name)
	}
}

func delegateIDs(rows map[string]delegateSnapshot) []string {
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	return ids
}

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

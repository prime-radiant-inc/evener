package activityquery

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

var errActivityHistoryUnavailable = errors.New("history unavailable")

func delegateIDs(rows map[string]DelegateRow) []string {
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func seedNestedCreatorJournals(t *testing.T, stateDir, rootID, middleID, leafID string, started time.Time) {
	t.Helper()
	middle := delegatestore.Descriptor{
		OwnerSessionID: rootID, VisibleSessionID: rootID,
		ChildSessionID: middleID, TranscriptRef: bucketref.RefFor("", middleID),
		Task: "middle", AgentType: "general", ToolNameCeiling: []string{"communicate"}, Resumable: true,
	}
	leaf := delegatestore.Descriptor{
		ParentDelegateID: "dlg_" + strings.TrimPrefix(middleID, "child"),
		OwnerSessionID:   rootID, VisibleSessionID: middleID,
		ChildSessionID: leafID, TranscriptRef: bucketref.RefFor("", leafID),
		Task: "leaf", AgentType: "general", ToolNameCeiling: []string{"communicate"}, Resumable: true,
	}
	writePastDelegates(t, stateDir, rootID, middle, leaf)
	savePastActivityMetaWithTreeRevision(t, stateDir, rootID, "Root", rootID, 0)
	savePastActivityMetaWithTreeRevision(t, stateDir, middleID, "Middle", rootID, 0)
	savePastActivityMetaWithTreeRevision(t, stateDir, leafID, "Leaf", rootID, 0)
	for _, item := range []struct {
		id    string
		jobID string
	}{
		{rootID, "job_root"},
		{leafID, "job_leaf"},
	} {
		writeTestJobLog(t, stateDir, item.id, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: item.jobID,
			Type: jobstore.JobShell, OwnerSessionID: item.id, VisibleToSession: item.id,
			StartedAt: &started, Description: item.id,
		})
	}
}

func appendDelegateAttentionTurn(t *testing.T, path, sessionID, attentionID string) {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("OpenWriterForSession: %v", err)
	}
	turn := schema.NewTurn(schema.TurnSteering, llm.User("attention"))
	turn.AttentionID = attentionID
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		_ = writer.Close()
		t.Fatalf("Record(DoorDurable) attention: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close attention writer: %v", err)
	}
}

func activityJobListFromEvents(t *testing.T, events ...jobstore.Event) *jobstore.List {
	t.Helper()
	jobsPath := writeTestJobLog(t, t.TempDir(), "list-fixture", events...)
	list, _, _, err := testJobFoldCache.Load(context.Background(), jobsPath, testScanJob)
	if err != nil {
		t.Fatalf("fold fixture journal: %v", err)
	}
	return list
}

func TestProjectActivitySession_ProjectsDelegateAndShell(t *testing.T) {
	t.Parallel()
	child := &SessionSnapshot{
		SessionID: "child", Ref: "local:child", Label: "Child",
		Jobs: activityJobListFromEvents(t,
			jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_child", Type: jobstore.JobShell, OwnerSessionID: "child"},
			jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_child", Status: jobstore.StatusCompleted},
		),
	}
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", Label: "Root", RootID: "root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_root", Type: jobstore.JobShell, OwnerSessionID: "root"}),
		Delegates: map[string]DelegateRow{
			"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "inspect child"),
		},
		Children: map[string]*SessionSnapshot{"child": child},
	}
	got := testProjectSession(snap, newActivityBudget())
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
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{
			"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "inspect child"),
		},
		Errors: map[string]error{"child": errActivityHistoryUnavailable},
	}
	got := testProjectSession(snap, newActivityBudget())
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
		row  DelegateRow
	}{
		{name: "missing child", row: DelegateRow{ID: "dlg_1", Descriptor: delegatestore.Descriptor{TranscriptRef: "local:child"}}},
		{name: "missing ref", row: DelegateRow{ID: "dlg_1", Descriptor: delegatestore.Descriptor{ChildSessionID: "child"}}},
		{name: "mismatched ref", row: DelegateRow{ID: "dlg_1", Descriptor: delegatestore.Descriptor{ChildSessionID: "child", TranscriptRef: "local:other"}}},
		{name: "cross boundary", row: DelegateRow{ID: "dlg_1", Descriptor: delegatestore.Descriptor{ChildSessionID: "child", TranscriptRef: "project:child"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := childSessionForStable(test.row); err == nil {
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
	load := func() (*SessionSnapshot, int, int, error) {
		loads++
		clock.NextRevision()
		return &SessionSnapshot{SessionID: "root", Ref: "local:root", RootID: "root"}, 0, 0, nil
	}
	if _, err := testProjectStableLiveTree(clock, "root", load); err == nil {
		t.Fatal("revision churn produced an inconsistent snapshot")
	}
	if loads != 8 {
		t.Fatalf("snapshot loads=%d, want 8", loads)
	}
}

func stableActivitySnapshot(id, ownerSessionID, childSessionID, task string) DelegateRow {
	return DelegateRow{
		ID:        id,
		Lifecycle: "idle",
		Phase:     delegatestore.PhaseIdle,
		Resumable: true,
		Descriptor: delegatestore.Descriptor{
			ChildSessionID: childSessionID,
			TranscriptRef:  bucketref.RefFor("", childSessionID),
			OwnerSessionID: ownerSessionID,
			Task:           task,
			AgentType:      "general",
			Resumable:      true,
		},
	}
}

type activityTestError struct{ message string }

func (e *activityTestError) Error() string { return e.message }

// TestSortedStableActivityDelegateIDs covers sortedDelegateIDs.
func TestSortedStableActivityDelegateIDs(t *testing.T) {
	t.Parallel()
	records := map[string]DelegateRow{
		"dlg_c": {},
		"dlg_a": {},
		"dlg_b": {},
	}
	got := sortedDelegateIDs(records)
	if len(got) != 3 || got[0] != "dlg_a" || got[1] != "dlg_b" || got[2] != "dlg_c" {
		t.Fatalf("sortedDelegateIDs = %v, want [dlg_a dlg_b dlg_c]", got)
	}
	// Empty map.
	if got := sortedDelegateIDs(nil); len(got) != 0 {
		t.Fatalf("empty map: %v", got)
	}
}

// TestSortedActivityChildIDs covers sortedChildIDs.
func TestSortedActivityChildIDs(t *testing.T) {
	t.Parallel()
	children := map[string]*SessionSnapshot{
		"child_z": {},
		"child_a": {},
		"child_m": {},
	}
	got := sortedChildIDs(children)
	if len(got) != 3 || got[0] != "child_a" || got[1] != "child_m" || got[2] != "child_z" {
		t.Fatalf("sortedChildIDs = %v, want [child_a child_m child_z]", got)
	}
	// Empty map.
	if got := sortedChildIDs(nil); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
}

// TestCloneActivityVisited covers cloneVisited.
func TestCloneActivityVisited(t *testing.T) {
	t.Parallel()
	visited := map[string]bool{"a": true, "b": false, "c": true}
	clone := cloneVisited(visited)
	if len(clone) != 3 || !clone["a"] || clone["b"] || !clone["c"] {
		t.Fatalf("clone = %v", clone)
	}
	// Mutating clone should not affect original.
	clone["d"] = true
	if visited["d"] {
		t.Fatal("mutating clone affected original")
	}
	// Empty map.
	empty := cloneVisited(nil)
	if len(empty) != 0 {
		t.Fatalf("empty: %v", empty)
	}
}

// delegateSnapshotWithPacket builds a DelegateRow carrying a terminal
// packet with metadata, exercising the packet-projection branches of
// projectDelegate.
func delegateSnapshotWithPacket(id, owner, child, task string, packet *delegatestore.TerminalPacket, outcome *delegatestore.Outcome) DelegateRow {
	row := stableActivitySnapshot(id, owner, child, task)
	row.LatestPacket = packet
	row.LastOutcome = outcome
	return row
}

func stableDelegateActivitySnapshot(row DelegateRow, children map[string]*SessionSnapshot, errors map[string]error) SessionSnapshot {
	return SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{row.ID: row},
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
		if got := delegateOutcome(tc.outcome); got != tc.want {
			t.Errorf("delegateOutcome(%q) = %q, want %q", tc.outcome, got, tc.want)
		}
	}
}

func TestActivityBranchComplete(t *testing.T) {
	t.Parallel()
	if !branchComplete(appwire.JobActivityBranchState{}) {
		t.Error("empty branch should be complete")
	}
	if branchComplete(appwire.JobActivityBranchState{Error: "boom"}) {
		t.Error("branch with error should not be complete")
	}
	if branchComplete(appwire.JobActivityBranchState{Truncated: true}) {
		t.Error("truncated branch should not be complete")
	}
	if branchComplete(appwire.JobActivityBranchState{Continuation: "abc"}) {
		t.Error("branch with continuation should not be complete")
	}
}

func TestActivitySessionLabel(t *testing.T) {
	t.Parallel()
	// Display name from SessionMeta takes priority.
	meta := schema.SessionMeta{ID: "sid", Name: "My Session"}
	if got := sessionLabel(meta); got != "My Session" {
		t.Fatalf("label = %q, want display name", got)
	}
	// Falls back to ID when no display name.
	meta = schema.SessionMeta{ID: "sid"}
	if got := sessionLabel(meta); got != "sid" {
		t.Fatalf("label = %q, want id", got)
	}
	// Falls back to ID when display name is whitespace.
	meta = schema.SessionMeta{ID: "sid", Name: "  "}
	if got := sessionLabel(meta); got != "sid" {
		t.Fatalf("label = %q, want id for whitespace name", got)
	}
	// Empty meta has no label.
	if got := sessionLabel(schema.SessionMeta{}); got != "" {
		t.Fatalf("label = %q, want empty", got)
	}
}

func TestSameActivityStateDir(t *testing.T) {
	t.Parallel()
	if !sameStateDir("", "") {
		t.Error("empty == empty should match")
	}
	if sameStateDir("", "/a") {
		t.Error("empty vs non-empty should not match")
	}
	if !sameStateDir("/a/b", "/a/b") {
		t.Error("same path should match")
	}
}

func TestProjectStableActivityDelegate_TerminalPacketMetadata(t *testing.T) {
	t.Parallel()
	// A delegate with a terminal packet carrying valid metadata exercises the
	// usage/worktree extraction paths.
	resumable := false
	valid := true
	metadata, _ := json.Marshal(delegatetree.TerminalPacketMetadata{
		CumulativeUsage: &schema.CumulativeUsage{InputTokens: 200, OutputTokens: 30, TotalTokens: 230},
		Worktree:        &delegatetree.TerminalWorktreeReport{Path: "/wt", Branch: "br", HeadSHA: "abc", Ahead: 2, Dirty: true},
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
	snap := stableDelegateActivitySnapshot(row, map[string]*SessionSnapshot{"child": {SessionID: "child", Ref: "local:child"}}, nil)
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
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
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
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
	snap := stableDelegateActivitySnapshot(row, map[string]*SessionSnapshot{"child": {SessionID: "wrong", Ref: "local:wrong"}}, nil)
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" || !strings.Contains(delegate.Branch.Error, "child link does not match") {
		t.Fatalf("expected mismatch error, got %q", delegate.Branch.Error)
	}
}

func TestProjectStableActivityDelegate_ChildUnavailable(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "inspect")
	// No Children map entry for "child".
	snap := stableDelegateActivitySnapshot(row, nil, nil)
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" || !strings.Contains(delegate.Branch.Error, "unavailable") {
		t.Fatalf("expected unavailable error, got %q", delegate.Branch.Error)
	}
}

func TestProjectStableActivityDelegate_MalformedChildLink(t *testing.T) {
	t.Parallel()
	// ChildSessionID present but TranscriptRef mismatch -> childSessionForStable errors.
	row := DelegateRow{
		ID:        "dlg_1",
		Lifecycle: "idle",
		Phase:     delegatestore.PhaseIdle,
		Descriptor: delegatestore.Descriptor{
			ChildSessionID: "child",
			TranscriptRef:  "local:other",
			OwnerSessionID: "root",
			Task:           "inspect",
		},
	}
	snap := stableDelegateActivitySnapshot(row, nil, nil)
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error == "" {
		t.Fatal("expected branch error for malformed child link")
	}
}

func TestProjectStableActivityDelegate_ErrorFromParentSnapshot(t *testing.T) {
	t.Parallel()
	row := stableActivitySnapshot("dlg_1", "root", "child", "inspect")
	snap := stableDelegateActivitySnapshot(row, nil, map[string]error{"child": errActivityHistoryUnavailable})
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.Branch.Error != errActivityHistoryUnavailable.Error() {
		t.Fatalf("branch error = %q, want %q", delegate.Branch.Error, errActivityHistoryUnavailable.Error())
	}
}

func TestProjectStableActivityDelegate_OutcomeWithoutEndedAt(t *testing.T) {
	t.Parallel()
	outcome := &delegatestore.Outcome{Status: delegatestore.OutcomeFailed, Reason: "boom"}
	row := delegateSnapshotWithPacket("dlg_1", "root", "child", "inspect", nil, outcome)
	snap := stableDelegateActivitySnapshot(row, map[string]*SessionSnapshot{"child": {SessionID: "child", Ref: "local:child"}}, nil)
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if delegate.RunEndedAt != "" {
		t.Errorf("RunEndedAt = %q, want empty for zero EndedAt", delegate.RunEndedAt)
	}
	if delegate.Outcome != "failed" || !delegate.Terminal {
		t.Errorf("outcome = %q terminal=%v", delegate.Outcome, delegate.Terminal)
	}
}

func TestAppendActivityPath(t *testing.T) {
	t.Parallel()
	got := appendPath([]string{"a", "b"}, "dlg_1")
	if !reflect.DeepEqual(got, []string{"a", "b", "dlg_1"}) {
		t.Fatalf("path = %v", got)
	}
	// Empty delegateID doesn't append.
	got = appendPath([]string{"a"}, "")
	if !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("path = %v, want [a]", got)
	}
	// Nil path + empty id = empty slice.
	got = appendPath(nil, "")
	if len(got) != 0 {
		t.Fatalf("path = %v, want empty", got)
	}
}

func TestAppendActivityBranchError(t *testing.T) {
	t.Parallel()
	var branch appwire.JobActivityBranchState
	appendBranchError(&branch, "first")
	if branch.Error != "first" {
		t.Fatalf("error = %q", branch.Error)
	}
	appendBranchError(&branch, "second")
	if branch.Error != "first; second" {
		t.Fatalf("error = %q, want joined", branch.Error)
	}
	// Empty message is a no-op.
	appendBranchError(&branch, "  ")
	if branch.Error != "first; second" {
		t.Fatalf("error = %q, should be unchanged", branch.Error)
	}
	// First message empty is a no-op.
	var b2 appwire.JobActivityBranchState
	appendBranchError(&b2, "  ")
	if b2.Error != "" {
		t.Fatalf("error = %q, want empty", b2.Error)
	}
}

func TestRecomputeActivitySession(t *testing.T) {
	t.Parallel()
	// nil is a no-op.
	recomputeSession(nil)
	// A session with a delegate child recomputes recursively.
	child := &appwire.JobActivitySession{
		SessionID: "child",
		Entries:   []appwire.JobActivityEntry{{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "j1", Status: "running"})}},
	}
	root := &appwire.JobActivitySession{
		SessionID: "root",
		Entries:   []appwire.JobActivityEntry{{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{Type: "delegate", Child: child}}},
	}
	recomputeSession(root)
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
	a := &SessionSnapshot{SessionID: "a", Ref: "local:a"}
	b := &SessionSnapshot{SessionID: "b", Ref: "local:b"}
	a.Children = map[string]*SessionSnapshot{"b": b}
	b.Children = map[string]*SessionSnapshot{"a": a}
	// Both have delegates so the projection recurses into children.
	a.Delegates = map[string]DelegateRow{"dlg_a": stableActivitySnapshot("dlg_a", "a", "b", "task")}
	b.Delegates = map[string]DelegateRow{"dlg_b": stableActivitySnapshot("dlg_b", "b", "a", "task")}
	got := testProjectSession(*a, newActivityBudget())
	// The cycle should produce a branch error on the second visit.
	// At least the top-level session should have projected.
	if got.SessionID != "a" {
		t.Fatalf("session = %q, want a", got.SessionID)
	}
}

func TestProjectActivitySession_UnsupportedJobType(t *testing.T) {
	t.Parallel()
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "j1", Type: jobstore.JobType("unknown"), OwnerSessionID: "root"}),
	}
	got := testProjectSession(snap, newActivityBudget())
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
	if got := snapshotPersistedRevision(nil, "root"); got != 0 {
		t.Fatalf("nil snapshot = %d, want 0", got)
	}
	// Empty snapshot with empty root falls back to session ID.
	snap := &SessionSnapshot{SessionID: "root", Revision: 5}
	if got := snapshotPersistedRevision(snap, ""); got != 5 {
		t.Fatalf("revision = %d, want 5", got)
	}
	// Matching root returns max revision across nodes and delegates.
	child := &SessionSnapshot{SessionID: "child", Revision: 10}
	snap = &SessionSnapshot{
		SessionID: "root", RootID: "root", Revision: 5,
		Delegates: map[string]DelegateRow{
			"dlg_1": {ID: "dlg_1", Revision: 8},
		},
		Children: map[string]*SessionSnapshot{"child": child},
	}
	if got := snapshotPersistedRevision(snap, "root"); got != 10 {
		t.Fatalf("revision = %d, want 10", got)
	}
	// Non-matching root node returns delegate revision only.
	snap = &SessionSnapshot{
		SessionID: "root", RootID: "other", Revision: 100,
		Delegates: map[string]DelegateRow{
			"dlg_1": {ID: "dlg_1", Revision: 3},
		},
	}
	if got := snapshotPersistedRevision(snap, "root"); got != 3 {
		t.Fatalf("revision = %d, want 3 (delegate only, node root mismatch)", got)
	}
}

func TestActivityFilterSnapshotToDelegate(t *testing.T) {
	t.Parallel()
	base := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root", Revision: 7,
		Jobs:        activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "j1", Type: jobstore.JobShell, OwnerSessionID: "root"}),
		Delegates:   map[string]DelegateRow{"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "task")},
		Diagnostics: []string{"diag1"},
	}
	child := &SessionSnapshot{SessionID: "child", Ref: "local:child"}
	filtered := filterSnapshotToDelegate(base, "dlg_1", child)
	if len(filtered.Delegates) != 1 || filtered.Delegates["dlg_1"].Descriptor.ChildSessionID != "child" {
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
	filtered2 := filterSnapshotToDelegate(base, "dlg_missing", child)
	if len(filtered2.Delegates) != 0 || len(filtered2.Children) != 0 {
		t.Fatalf("missing delegate should produce empty maps")
	}
}

// TestProjectStableActivityDelegateCarriesNeedsAttention pins the second
// producer of the shared dot's attention input: the activity tree's delegate
// row carries the open run's NeedsAttention fact.
func TestProjectStableActivityDelegateCarriesNeedsAttention(t *testing.T) {
	t.Parallel()
	row := DelegateRow{
		ID:             "dlg_attention",
		Descriptor:     delegatestore.Descriptor{ChildSessionID: "child", Task: "wait for the answer"},
		Phase:          delegatestore.PhaseRunning,
		CurrentRunOpen: true,
		NeedsAttention: true,
	}
	snap := stableDelegateActivitySnapshot(row, map[string]*SessionSnapshot{"child": {SessionID: "child", Ref: "local:child"}}, nil)
	delegate := projectDelegate(snap, row, newActivityBudget(), 0, nil, 0)
	if !delegate.NeedsAttention {
		t.Fatal("JobActivityDelegate lost the delegate's NeedsAttention")
	}
}

// Retired delegate job rows are kept in the journal and ignored: they are not an
// unsupported type, so they do not leave the branch with a permanent error.
func TestProjectActivitySession_RetiredDelegateRecordsAreNotBranchErrors(t *testing.T) {
	t.Parallel()
	snap := SessionSnapshot{SessionID: "root", Ref: "local:root", Jobs: activityJobListFromEvents(t,
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_legacy_delegate", Type: jobstore.JobType(jobstore.DelegateResourceType), OwnerSessionID: "root"},
		jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_legacy_delegate", Status: jobstore.StatusStopped},
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_shell", Type: jobstore.JobShell, OwnerSessionID: "root"},
	)}
	got := testProjectSession(snap, newActivityBudget())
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
	snap := SessionSnapshot{SessionID: "root", Ref: "local:root", Jobs: activityJobListFromEvents(t, events...)}
	got := testProjectSession(snap, newActivityBudget())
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
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "j1", Type: jobstore.JobType("unknown"), OwnerSessionID: "root"}),
	}
	got := testProjectSession(snap, newActivityBudget())
	want := fmt.Sprintf("job %q has unsupported type %q", "j1", jobstore.JobType("unknown"))
	if got.Branch.Error != want {
		t.Fatalf("branch error = %q, want %q", got.Branch.Error, want)
	}
}

// TestTruncateActivityText_DoesNotMaterializeTheInput pins that capping the
// output also bounds the work. Truncating must not allocate proportional to the
// input: the earlier []rune(s) implementation turned a 4 MiB label into a
// ~16 MiB slice to keep 200 runes, defeating the memory bound the cap exists
// for.
func TestTruncateActivityText_DoesNotMaterializeTheInput(t *testing.T) {
	// Not parallel: it measures process-wide allocation.
	input := strings.Repeat("a", MaxEncodedBytes) // 4 MiB
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got := activitybound.Truncate(input, activitybound.MaxLabelRunes)
	runtime.ReadMemStats(&after)
	if n := len([]rune(got)); n != activitybound.MaxLabelRunes {
		t.Fatalf("label = %d runes, want %d", n, activitybound.MaxLabelRunes)
	}
	// 64 KiB is far below the input and far above the few hundred bytes the
	// result costs, so it separates "walked the prefix" from "copied it all".
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("allocated %d bytes to cap a %d-byte string at %d runes: truncation materialized the input", allocated, len(input), activitybound.MaxLabelRunes)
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
	child := &SessionSnapshot{SessionID: "child", Ref: "local:child"}
	child.Jobs = activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_child", Type: jobstore.JobShell, OwnerSessionID: "child"})
	row := stableActivitySnapshot("dlg_0", "root", "child", "brief")
	row.Descriptor.OriginToolCallID = strings.Repeat("t", 4096)
	row.Descriptor.OriginItemID = strings.Repeat("i", 4096)
	row.LastOutcome = &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, Reason: huge}
	root := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{"dlg_0": row},
		Children:  map[string]*SessionSnapshot{"child": child},
	}

	got, err := ProjectBoundedTree(root, "root", 0, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), MaxEncodedBytes)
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
// ancestor chain (up to maxContinuationPathLength sessions), and
// per-field rune caps do not bound their sum — the more so because JSON encodes
// a control rune as six bytes. A deepest-possible chain of control-character
// prose must still fit, with no entry to drop.
func TestProjectBoundedActivityTree_BoundsMaxDepthAncestorChain(t *testing.T) {
	t.Parallel()
	const levels = maxContinuationPathLength
	prose := strings.Repeat("\x01", activitybound.MaxDelegateProseRunes)
	warnings := make([]string, maxDelegateWarnings)
	for i := range warnings {
		warnings[i] = strings.Repeat("\x01", maxDelegateWarningRunes)
	}
	leaf := &SessionSnapshot{SessionID: fmt.Sprintf("s%d", levels), Ref: fmt.Sprintf("local:s%d", levels)}
	node := leaf
	for i := levels - 1; i >= 0; i-- {
		ownerID := fmt.Sprintf("s%d", i)
		childID := node.SessionID
		row := stableActivitySnapshot(fmt.Sprintf("dlg_%d", i), ownerID, childID, prose)
		row.Descriptor.Description = prose
		row.NotResumableReason = prose
		row.LastOutcome = &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, Reason: prose}
		row.LatestPacket = &delegatestore.TerminalPacket{
			Message:                json.RawMessage(`"` + strings.Repeat("m", MaxDelegatePayloadBytes) + `"`),
			StructuredResult:       json.RawMessage(`"` + strings.Repeat("s", MaxDelegatePayloadBytes) + `"`),
			StructuredResultReason: prose,
			Warnings:               warnings,
		}
		node = &SessionSnapshot{
			SessionID: ownerID, Ref: "local:" + ownerID, RootID: "root",
			Delegates: map[string]DelegateRow{row.ID: row},
			Children:  map[string]*SessionSnapshot{childID: node},
		}
	}

	got, err := ProjectBoundedTree(*node, "root", -levels, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), MaxEncodedBytes)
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
// MaxEncodedBytes with no entry left to drop. The label is capped at
// projection time instead, and the page fits.
func TestProjectBoundedActivityTree_CapsTheSessionLabel(t *testing.T) {
	t.Parallel()
	prompt := strings.Repeat("p", 4<<20) // a 4MB OriginalPrompt
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Label: prompt,
	}
	got, err := ProjectBoundedTree(snap, "root", 0, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), MaxEncodedBytes)
	}
	if got.Root.Branch.Error != "" {
		t.Fatalf("branch error = %q, want none: the label is capped, not reported as unfittable", got.Root.Branch.Error)
	}
	if n := len([]rune(got.Root.Label)); n > activitybound.MaxLabelRunes {
		t.Fatalf("label = %d runes, want at most %d", n, activitybound.MaxLabelRunes)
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
	prose := strings.Repeat("t", 3*activitybound.MaxDelegateProseRunes)
	row := stableActivitySnapshot("dlg_1", "root", "child", prose)
	row.Descriptor.Description = prose
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{"dlg_1": row},
	}
	got := testProjectSession(snap, newActivityBudget())
	if len(got.Entries) != 1 || got.Entries[0].Delegate == nil {
		t.Fatalf("entries = %+v, want one delegate", got.Entries)
	}
	delegate := got.Entries[0].Delegate
	for name, value := range map[string]string{
		"Mandate":     delegate.Mandate,
		"Task":        delegate.Task,
		"Description": delegate.Description,
	} {
		if n := len([]rune(value)); n > activitybound.MaxDelegateProseRunes {
			t.Fatalf("delegate %s = %d runes, want at most %d", name, n, activitybound.MaxDelegateProseRunes)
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
	markEnvelopeTooLarge(&session, MaxEncodedBytes+1)
	if session.Branch.Continuation != "" {
		t.Fatalf("continuation %q survived a page that can render nothing", session.Branch.Continuation)
	}
	if !strings.Contains(session.Branch.Error, "no entries rendered") {
		t.Fatalf("branch error = %q, want it to report the response's own size", session.Branch.Error)
	}
	if want := strconv.Itoa(MaxEncodedBytes + 1); !strings.Contains(session.Branch.Error, want) {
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
	if got := activitybound.Truncate(withinRunes, activitybound.MaxLabelRunes); got != withinRunes {
		t.Fatalf("150-rune string was altered to %q", got)
	}

	long := strings.Repeat("é", activitybound.MaxLabelRunes+50)
	got := activitybound.Truncate(long, activitybound.MaxLabelRunes)
	if !utf8.ValidString(got) {
		t.Fatalf("truncation split a multi-byte rune: %q", got)
	}
	if n := len([]rune(got)); n != activitybound.MaxLabelRunes {
		t.Fatalf("truncated to %d runes, want %d", n, activitybound.MaxLabelRunes)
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
	warnings := make([]string, maxDelegateWarnings+4)
	for i := range warnings {
		warnings[i] = strings.Repeat("w", maxDelegateWarningRunes*2)
	}
	row.LatestPacket = &delegatestore.TerminalPacket{
		Message:                json.RawMessage(`"` + strings.Repeat("m", MaxDelegatePayloadBytes) + `"`),
		StructuredResult:       json.RawMessage(`"` + strings.Repeat("s", MaxDelegatePayloadBytes) + `"`),
		StructuredResultReason: strings.Repeat("r", activitybound.MaxDelegateProseRunes*2),
		Warnings:               warnings,
	}
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{"dlg_1": row},
	}
	got := testProjectSession(snap, newActivityBudget())
	delegate := got.Entries[0].Delegate
	if delegate.Message != nil {
		t.Fatalf("Message = %d bytes, want it omitted over the %d-byte cap", len(delegate.Message), MaxDelegatePayloadBytes)
	}
	if delegate.StructuredResult != nil {
		t.Fatalf("StructuredResult = %d bytes, want it omitted over the %d-byte cap", len(delegate.StructuredResult), MaxDelegatePayloadBytes)
	}
	if n := len([]rune(delegate.StructuredReason)); n > activitybound.MaxDelegateProseRunes {
		t.Fatalf("StructuredReason = %d runes, want at most %d", n, activitybound.MaxDelegateProseRunes)
	}
	if len(delegate.Warnings) != maxDelegateWarnings+1 {
		t.Fatalf("Warnings = %d entries, want %d plus the omission note", len(delegate.Warnings), maxDelegateWarnings)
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
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root",
		Jobs: activityJobListFromEvents(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: strings.Repeat("j", 4<<10), Type: jobstore.JobType("unknown"), OwnerSessionID: "root"}),
	}
	got := testProjectSession(snap, newActivityBudget())
	if !strings.Contains(got.Branch.Error, "…") {
		t.Fatalf("branch error = %q, want the offender identifier capped", got.Branch.Error)
	}
	if len(got.Branch.Error) > 4*activitybound.MaxLabelRunes {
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
	oversized := MaxDelegatePayloadBytes * 4
	leaf := &SessionSnapshot{SessionID: "s3", Ref: "local:s3"}
	node := leaf
	for i := depth - 1; i >= 0; i-- {
		ownerID := fmt.Sprintf("s%d", i)
		childID := node.SessionID
		row := stableActivitySnapshot(fmt.Sprintf("dlg_%d", i), ownerID, childID, "brief")
		row.LatestPacket = &delegatestore.TerminalPacket{
			Message:                json.RawMessage(`"` + strings.Repeat("m", oversized) + `"`),
			StructuredResult:       json.RawMessage(`"` + strings.Repeat("s", oversized) + `"`),
			StructuredResultReason: strings.Repeat("r", activitybound.MaxDelegateProseRunes*4),
			Warnings:               []string{strings.Repeat("w", maxDelegateWarningRunes*4)},
		}
		node = &SessionSnapshot{
			SessionID: ownerID, Ref: "local:" + ownerID, RootID: "root",
			Delegates: map[string]DelegateRow{row.ID: row},
			Children:  map[string]*SessionSnapshot{childID: node},
		}
	}

	// startDepth = -depth is exactly how a continuation to the leaf is loaded:
	// every session above it is an ancestor the page cannot drop.
	got, err := ProjectBoundedTree(*node, "root", -depth, 0, 0, time.Unix(10, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxEncodedBytes {
		t.Fatalf("page = %d bytes, over the %d-byte limit", len(raw), MaxEncodedBytes)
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
		if n := len([]rune(delegate.StructuredReason)); n > activitybound.MaxDelegateProseRunes {
			t.Fatalf("ancestor %d StructuredReason = %d runes, want at most %d", i, n, activitybound.MaxDelegateProseRunes)
		}
		if n := len(delegate.Warnings); n > maxDelegateWarnings+1 {
			t.Fatalf("ancestor %d warnings = %d, want at most %d plus the note", i, n, maxDelegateWarnings)
		}
		if delegate.Child == nil {
			t.Fatalf("ancestor %d has no child to descend into", i)
		}
		session = delegate.Child
	}
}

func TestProjectActivitySession_TruncatesStableRowsWithScopedContinuation(t *testing.T) {
	t.Parallel()
	delegates := make(map[string]DelegateRow, MaxWorkUnits+1)
	for i := range MaxWorkUnits + 1 {
		id := "dlg_" + strings.Repeat("x", i%3) + time.Unix(int64(i+1), 0).UTC().Format("150405")
		delegates[id] = stableActivitySnapshot(id, "root", "child_"+id, "task")
	}
	snap := SessionSnapshot{SessionID: "root", Ref: "local:root", RootID: "root", Delegates: delegates}
	tree, err := ProjectBoundedTree(snap, "root", 0, 0, 1, time.Unix(1, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Root.Branch.Truncated || tree.Root.Branch.Continuation == "" {
		t.Fatalf("branch=%+v", tree.Root.Branch)
	}
	if _, err := decodeContinuation(tree.Root.Branch.Continuation, "other-root"); err == nil {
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
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{"dlg_1": row},
		// Nothing under the bound is loaded, so there is no child entry.
		Children: map[string]*SessionSnapshot{},
	}
	budget := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0)
	// maxDepth is 32; depth 32 is the bound.
	delegate := projectDelegate(snap, row, budget, 32, nil, 0)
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
	if !consumeWorkUnit(budget, 1) {
		t.Error("unbounded budget should allow work")
	}
	// Bounded budget at limit refuses.
	bounded := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0)
	bounded.usedWork = bounded.maxWorkUnits
	if consumeWorkUnit(bounded, 1) {
		t.Error("budget at limit should refuse")
	}
	// Negative units clamp to 0.
	bounded2 := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0)
	if !consumeWorkUnit(bounded2, -5) {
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
	if b == nil || !b.bounded || b.rootID != "root" || b.maxWorkUnits != MaxWorkUnits || b.maxDepth != MaxNewDepth || b.revision != 17 {
		t.Fatalf("bounded budget = %+v", b)
	}
	if !b.now.Equal(now) {
		t.Fatalf("now = %v, want %v", b.now, now)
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

	cache := testNewHistoricalCache(context.Background(), "")
	rootRows, _, _, err := testLoadHistoricalStableActivity(cache, stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("testLoadHistoricalStableActivity(root): %v", err)
	}
	if _, ok := rootRows["dlg_middle"]; !ok {
		t.Fatalf("root roster = %v, want the delegate it created", delegateIDs(rootRows))
	}
	if _, ok := rootRows["dlg_leaf"]; ok {
		t.Fatalf("root roster = %v, want the nested delegate attributed to its creator", delegateIDs(rootRows))
	}

	creatorRows, _, _, err := testLoadHistoricalStableActivity(cache, stateDir, rootID, "childmiddle")
	if err != nil {
		t.Fatalf("testLoadHistoricalStableActivity(creator): %v", err)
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
				writeTestJobLog(t, stateDir, sessionID, jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: started, JobID: "job_middle", Type: jobstore.JobShell,
					OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &started,
				})
			},
		},
		{
			name: "unreadable jobs journal",
			makeUnavailable: func(t *testing.T, stateDir, sessionID string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "jobs.jsonl"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			recover: func(t *testing.T, stateDir, sessionID string) {
				t.Helper()
				if err := os.Remove(filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "jobs.jsonl")); err != nil {
					t.Fatal(err)
				}
				started := time.Unix(9_002, 0).UTC()
				writeTestJobLog(t, stateDir, sessionID, jobstore.Event{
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

			tree, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
			if err != nil {
				t.Fatalf("testLoadJobActivityTree: %v", err)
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
			tree, err = testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
			if err != nil {
				t.Fatalf("testLoadJobActivityTree after recovery: %v", err)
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

	journalPath := filepath.Join(schema.SessionWorkDir(stateDir, middleID), "jobs.jsonl")
	if err := os.MkdirAll(journalPath, 0o755); err != nil {
		t.Fatal(err)
	}
	params := appwire.JobsListParams{Continuation: encodeContinuation(Continuation{
		Version:        continuationVersion,
		RootID:         rootID,
		SessionID:      middleID,
		Path:           []string{"dlg_" + strings.TrimPrefix(middleID, "child")},
		JobsUnreadable: true,
	})}
	rootLoc := sessionLocator{stateDir: stateDir, sessionID: rootID}

	degraded, _, _, err := loadActivitySnapshotForParams(context.Background(), testTreeCaches(), rootLoc, nil, params)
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
	writeTestJobLog(t, stateDir, middleID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_middle", Type: jobstore.JobShell,
		OwnerSessionID: middleID, VisibleToSession: middleID, StartedAt: &started,
	})
	if _, _, _, err := loadActivitySnapshotForParams(context.Background(), testTreeCaches(), rootLoc, nil, params); err == nil {
		t.Fatal("expected the continuation to be rejected after the jobs journal became readable")
	}
}

// Both mint sites must carry the degraded session's unreadable condition, or
// a continuation the service itself hands out is refused on its first resume
// with "the underlying journal changed" while the journal is still unreadable.
func TestActivityContinuationMintsCarryJobsUnreadable(t *testing.T) {
	t.Parallel()
	own := sessionEpochs{jobsUnreadable: true}

	var marked appwire.JobActivitySession
	markSessionTruncated(&marked, newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 0), "child", nil, 0, own)
	assertJobsUnreadableContinuation(t, "markSessionTruncated", marked.Branch.Continuation)

	trimmed := appwire.JobActivitySession{SessionID: "child"}
	mintTrimContinuation(trimmedEntry{session: &trimmed}, "root", 0, map[string]sessionEpochs{"child": own}, 0)
	assertJobsUnreadableContinuation(t, "mintTrimContinuation", trimmed.Branch.Continuation)
}

func assertJobsUnreadableContinuation(t *testing.T, name, token string) {
	t.Helper()
	if token == "" {
		t.Fatalf("%s minted no continuation", name)
	}
	cont, err := decodeContinuation(token, "root")
	if err != nil {
		t.Fatalf("%s continuation decode: %v", name, err)
	}
	if !cont.JobsUnreadable {
		t.Fatalf("%s continuation JobsUnreadable = false, want the degraded target's true", name)
	}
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

	loaded, err := testLoadHistoricalBase(stateDir, sessionID, true, testNewHistoricalCache(context.Background(), ""))
	if err != nil {
		t.Fatalf("testLoadHistoricalBase: %v", err)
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

	loaded, err := testLoadHistoricalBase(stateDir, sessionID, false, testNewHistoricalCache(context.Background(), ""))
	if err != nil {
		t.Fatalf("testLoadHistoricalBase: %v", err)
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

	loaded, err := testLoadHistoricalBase(stateDir, sessionID, true, testNewHistoricalCache(context.Background(), ""))
	if err != nil {
		t.Fatalf("testLoadHistoricalBase: %v", err)
	}
	if loaded.snapshot.Usage != nil {
		t.Errorf("snapshot.Usage = %+v, want nil for a transcript with no token data", loaded.snapshot.Usage)
	}
}

// TestLoadHistoricalActivityBaseRejectsUnsafeSessionID is a kata 1gc4 sibling
// site: sessionID here can arrive as a descendant ID pulled out of a
// persisted job record (buildContinuationAt), not only as an
// already-indexed root, so it must be refused before either the meta load or
// the jobs.jsonl path join below it — both of which happen unconditionally,
// the second one even when the meta load itself fails.
func TestLoadHistoricalActivityBaseRejectsUnsafeSessionID(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	_, err := testLoadHistoricalBase(stateDir, "../escaped", true, testNewHistoricalCache(context.Background(), ""))
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("testLoadHistoricalBase(%q) error = %v, want schema.ErrInvalidSessionID", "../escaped", err)
	}
}

func TestActivityUsageFromCumulative(t *testing.T) {
	t.Parallel()
	if got := UsageFromCumulative(nil); got != nil {
		t.Fatalf("nil usage = %+v, want nil", got)
	}
	zero := schema.CumulativeUsage{}
	if got := UsageFromCumulative(&zero); got != nil {
		t.Fatalf("zero usage = %+v, want nil", got)
	}
	usage := &schema.CumulativeUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 20, TotalTokens: 170}
	got := UsageFromCumulative(usage)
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
	child := &SessionSnapshot{SessionID: "child", Ref: "local:child", Usage: want}
	snap := SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]DelegateRow{"dlg_1": stableActivitySnapshot("dlg_1", "root", "child", "inspect")},
		Children:  map[string]*SessionSnapshot{"child": child},
	}
	delegate := projectDelegate(snap, snap.Delegates["dlg_1"], newActivityBudget(), 0, nil, 0)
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
	writeTestJobLog(t, stateDir, sessionID,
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

func TestTrimActivityTreeToFit(t *testing.T) {
	t.Parallel()
	// A small tree fits within MaxEncodedBytes and is returned as-is.
	tree := appwire.JobActivityTree{
		Revision: 1,
		Root: appwire.JobActivitySession{
			SessionID: "root", Ref: "local:root",
			Entries: []appwire.JobActivityEntry{{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "j1"})}},
		},
	}
	got, err := trimTreeToFit(tree, "root", nil, 0, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Root.Entries) != 1 {
		t.Fatalf("entries = %d, want 1 (tree fits)", len(got.Root.Entries))
	}
	if got.Root.Branch.Truncated {
		t.Error("small tree should not be truncated")
	}
}

func TestTrimActivityTreeToFit_TrimsExcessEntries(t *testing.T) {
	t.Parallel()
	// Build a tree whose encoded size exceeds MaxEncodedBytes (4MB).
	// We do this by creating many entries with large descriptions.
	big := strings.Repeat("x", 10000)
	entries := make([]appwire.JobActivityEntry, 0, 600)
	for range 600 {
		entries = append(entries, appwire.JobActivityEntry{
			Kind: "shell",
			Job:  new(appwire.JobActivityJob{JobID: "j", Description: big, Status: "completed", Terminal: true}),
		})
	}
	tree := appwire.JobActivityTree{
		Revision: 1,
		Root: appwire.JobActivitySession{
			SessionID: "root", Ref: "local:root",
			Entries: entries,
		},
	}
	got, err := trimTreeToFit(tree, "root", nil, 0, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Root.Branch.Truncated {
		t.Fatal("expected tree to be truncated after trimming")
	}
	if got.Root.Branch.Continuation == "" {
		t.Fatal("expected continuation token after trimming")
	}
	if len(got.Root.Entries) >= 600 {
		t.Fatalf("expected fewer entries after trimming, got %d", len(got.Root.Entries))
	}
}

// captureActivityLog swaps the default logger so a test can read what was
// reported and keep the run's output pristine.
func captureActivityLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(restore) })
	return &logged
}

// activityTreeWithSkippedEntryOverrun builds a page whose only entry cannot
// fit and whose label leaves slack bytes beyond the entry-less page size.
func activityTreeWithSkippedEntryOverrun(t *testing.T, slack int) appwire.JobActivityTree {
	t.Helper()
	// What the trim leaves behind once the page's only entry is gone: no
	// entries, truncated, one continuation token.
	shape := appwire.JobActivityTree{Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root", Entries: []appwire.JobActivityEntry{},
	}}
	shape.Root.Branch.Truncated = true
	shape.Root.Branch.Continuation = encodeContinuation(Continuation{
		Version: continuationVersion, RootID: "root", SessionID: "root",
	})
	recomputeSession(&shape.Root)
	entryless, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	label := strings.Repeat("p", MaxEncodedBytes-len(entryless)-slack)
	return appwire.JobActivityTree{Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root", Label: label,
		Entries: []appwire.JobActivityEntry{{Kind: "shell", Job: new(appwire.JobActivityJob{
			JobID: "job_huge", Description: strings.Repeat("h", MaxEncodedBytes),
		})}},
	}}
}

// TestTrimActivityTreeToFit_SkipIsMeasuredWithTheTokenItCarries pins that a
// page too tight even for the advanced position is recognised as such rather
// than assumed to fit. Advancing past the skipped entry lengthens the
// continuation, so a page weighed with the position it is leaving behind has
// not been weighed at all. The advance still stands — a page the client can
// never get past is worse than one a token's length over the limit — but the
// overrun is now a measured, logged decision instead of an unnoticed one.
func TestTrimActivityTreeToFit_SkipIsMeasuredWithTheTokenItCarries(t *testing.T) {
	// Not parallel: this swaps the default logger to read what was reported
	// and to keep the run's output pristine.
	logged := captureActivityLog(t)
	// Four bytes of slack: less than the advanced token itself costs.
	tree := activityTreeWithSkippedEntryOverrun(t, 4)

	got, err := trimTreeToFit(tree, "root", nil, 0, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	cont, err := decodeContinuation(got.Root.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode continuation: %v", err)
	}
	if cont.ResumeIndex != 1 {
		t.Fatalf("ResumeIndex = %d, want 1 -- the entry fits no page, so the position moves whatever it costs", cont.ResumeIndex)
	}
	if got.Root.Branch.Error != "" {
		t.Fatalf("branch error = %q, want none -- a page with no room for the advance has none for a sentence either", got.Root.Branch.Error)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "job_huge") {
		t.Fatalf("server log %q does not name the entry, so a %d-byte response over the %d-byte limit goes unreported", logged.String(), len(raw), MaxEncodedBytes)
	}
	// The logged size is the proof the page was weighed with this token
	// rather than assumed to fit once the entry was gone.
	if want := fmt.Sprintf("bytes=%d", len(raw)); !strings.Contains(logged.String(), want) {
		t.Fatalf("server log %q does not carry %s -- the overrun was never measured", logged.String(), want)
	}
}

// TestTrimActivityTreeToFit_EnvelopeTooLargeLeavesConsistentCounts pins that
// a page reporting its own fixed parts as over the limit says so in its
// counts too. Completeness is derived from the branch, so an error written
// after the last aggregation leaves a page that carries a failure and calls
// itself complete — a reader trusting the summary never looks at the error.
func TestTrimActivityTreeToFit_EnvelopeTooLargeLeavesConsistentCounts(t *testing.T) {
	t.Parallel()
	// No entries at all: nothing is dropped, so nothing else marks the page
	// incomplete on the way.
	tree := appwire.JobActivityTree{Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root",
		Label:   strings.Repeat("p", MaxEncodedBytes+(16<<10)),
		Entries: []appwire.JobActivityEntry{},
	}}

	got, err := trimTreeToFit(tree, "root", nil, 0, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Root.Branch.Error == "" {
		t.Fatal("expected the page to report that it cannot carry an entry")
	}
	if got.Root.Counts.Complete {
		t.Fatalf("counts = %+v, want Complete false alongside branch error %q", got.Root.Counts, got.Root.Branch.Error)
	}
}

// TestTrimActivityTreeToFit_SkipDiagnosticStaysInsideTheLimit pins that the
// message a skip writes is measured as part of the page. The diagnostic and
// the advanced token are bytes the client receives like any other, so a page
// that only fits once the entry is gone can still be pushed back over by the
// sentence explaining why it is gone — and a response over the limit is the
// one thing the whole trim exists to prevent.
func TestTrimActivityTreeToFit_SkipDiagnosticStaysInsideTheLimit(t *testing.T) {
	// Not parallel: the silent tier warns through the default logger, which
	// this test swaps out to keep the run's output pristine and to read what
	// was reported.
	logged := captureActivityLog(t)
	// Pad the label until that entry-less page sits just under the cap: room
	// for the advanced token, none for the shortest sentence explaining it.
	tree := activityTreeWithSkippedEntryOverrun(t, 32)

	got, err := trimTreeToFit(tree, "root", nil, 0, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxEncodedBytes {
		t.Fatalf("trimmed response is %d bytes, %d over the %d-byte limit -- a skip has to be measured with the diagnostic it writes", len(raw), len(raw)-MaxEncodedBytes, MaxEncodedBytes)
	}
	// Having no room for the explanation is not a reason to hand back a token
	// that produces this same page forever.
	cont, err := decodeContinuation(got.Root.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode continuation: %v", err)
	}
	if cont.ResumeIndex != 1 {
		t.Fatalf("ResumeIndex = %d, want 1 -- the entry fits no page, so the token has to advance past it whether or not the page can say so", cont.ResumeIndex)
	}
	if !strings.Contains(logged.String(), "job_huge") {
		t.Fatalf("server log %q does not name the entry the page could not report", logged.String())
	}
}

func TestTrimActivityTrailingEntry_EmptyReturnsFalse(t *testing.T) {
	t.Parallel()
	session := &appwire.JobActivitySession{SessionID: "root"}
	if _, ok := trimTrailingEntry(session, "root", nil, nil, 0, trimResume{}); ok {
		t.Error("empty entries should return false")
	}
	if _, ok := trimTrailingEntry(nil, "root", nil, nil, 0, trimResume{}); ok {
		t.Error("nil session should return false")
	}
}

// activitySessionWithChildJobs builds a root whose delegate entry owns a
// child session carrying the given shell jobs.
func activitySessionWithChildJobs(jobIDs ...string) (*appwire.JobActivitySession, *appwire.JobActivitySession) {
	entries := make([]appwire.JobActivityEntry, 0, len(jobIDs))
	for _, id := range jobIDs {
		entries = append(entries, appwire.JobActivityEntry{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: id})})
	}
	child := &appwire.JobActivitySession{SessionID: "child", Entries: entries}
	session := &appwire.JobActivitySession{
		SessionID: "root",
		Entries: []appwire.JobActivityEntry{
			{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{DelegateID: "dlg_1", Child: child}},
		},
	}
	return session, child
}

func TestTrimActivityTrailingEntry_DelegateChildRecurses(t *testing.T) {
	t.Parallel()
	session, child := activitySessionWithChildJobs("j1")
	if _, ok := trimTrailingEntry(session, "root", nil, nil, 0, trimResume{}); !ok {
		t.Fatal("expected trailing entry to be trimmed")
	}
	// The recursive call trims the child's entry and returns true; the
	// root's delegate entry is NOT removed (the recursion already made
	// progress). The root is marked truncated.
	if len(session.Entries) != 1 {
		t.Fatalf("entries = %d, want 1 (delegate entry kept, child trimmed)", len(session.Entries))
	}
	// The root's branch is not marked truncated — only the child's is,
	// since the recursion made progress inside the child and returned true.
	if len(child.Entries) != 0 {
		t.Fatalf("child entries = %d, want 0 (child's trailing entry trimmed)", len(child.Entries))
	}
	if !child.Branch.Truncated {
		t.Error("child should be truncated")
	}
}

// TestTrimActivityTrailingEntry_EmbedsEpochsInContinuation asserts
// trimTrailingEntry mints a continuation carrying the trimmed
// session's own JobsEpoch/DelegatesEpoch from the projection snapshot,
// rather than the zero value: omitting them would weaken the staleness
// check a resumed continuation relies on. The per-session epochs map
// lets a nested session (whose own JobsEpoch differs from its
// ancestors') get ITS OWN epoch embedded, not an ancestor's.
func TestTrimActivityTrailingEntry_EmbedsEpochsInContinuation(t *testing.T) {
	t.Parallel()
	session, child := activitySessionWithChildJobs("j1")
	epochs := map[string]sessionEpochs{
		"root":  {jobs: 7, delegates: 9},
		"child": {jobs: 42, delegates: 9},
	}
	if _, ok := trimTrailingEntry(session, "root", nil, epochs, 17, trimResume{}); !ok {
		t.Fatal("expected trailing entry to be trimmed")
	}
	if child.Branch.Continuation == "" {
		t.Fatal("expected a continuation token on the trimmed child")
	}
	cont, err := decodeContinuation(child.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cont.JobsEpoch != 42 {
		t.Fatalf("JobsEpoch = %d, want 42 (the CHILD's own epoch, not the root's 7)", cont.JobsEpoch)
	}
	if cont.DelegatesEpoch != 9 {
		t.Fatalf("DelegatesEpoch = %d, want 9 (the shared root delegates epoch)", cont.DelegatesEpoch)
	}
	if cont.Revision != 17 {
		t.Fatalf("Revision = %d, want 17 (the root's live-clock revision at mint time)", cont.Revision)
	}
}

// TestMarkActivitySessionTruncated_EmbedsRevisionInContinuation asserts
// markSessionTruncated mints a continuation carrying the root's
// live-clock Revision (budget.revision) -- the value a live resume's
// staleness check compares against to detect a mutation between mint and
// resume. Its JobsEpoch/DelegatesEpoch threading is exercised elsewhere.
func TestMarkActivitySessionTruncated_EmbedsRevisionInContinuation(t *testing.T) {
	t.Parallel()
	session := &appwire.JobActivitySession{SessionID: "root"}
	budget := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 17)
	markSessionTruncated(session, budget, "root", nil, 3, sessionEpochs{jobs: 42, delegates: 9})
	if session.Branch.Continuation == "" {
		t.Fatal("expected a continuation token")
	}
	cont, err := decodeContinuation(session.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cont.Revision != 17 {
		t.Fatalf("Revision = %d, want 17 (the budget's live-clock revision at mint time)", cont.Revision)
	}
}

// TestTrimActivityTrailingEntry_MintsResumedSessionsOwnIndex asserts a trim
// on the session a page RESUMED mints that session's own entry position,
// not the position within the entries this page happened to render: the
// page started at the continuation's ResumeIndex, so a mint that ignores it
// points back into the page it just returned. The offset belongs to exactly
// one depth — the resumed session's — so a trim on the root one hop
// shallower neither takes the offset nor treats its last remaining entry as
// unrenderable: it mints its own top-relative position, and the page that
// re-targets it delivers the entry.
func TestTrimActivityTrailingEntry_MintsResumedSessionsOwnIndex(t *testing.T) {
	t.Parallel()
	session, child := activitySessionWithChildJobs("j1", "j2")
	// The page resumed the child, one hop down, at its sixth entry: j1 and
	// j2 are the child's entries 5 and 6.
	resume := trimResume{depth: 1, index: 5}
	if _, ok := trimTrailingEntry(session, "root", nil, nil, 0, resume); !ok {
		t.Fatal("expected the child's trailing entry to be trimmed")
	}
	cont, err := decodeContinuation(child.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode child continuation: %v", err)
	}
	if cont.ResumeIndex != 6 {
		t.Fatalf("child ResumeIndex = %d, want 6 (the child's own entry after j1, not this page's index 1)", cont.ResumeIndex)
	}

	// The child's last remaining entry is trimmed next. It empties the
	// page's own target, so the caller may find it unrepresentable and skip
	// it: that skip lands past the entry's own position, not past this
	// page's index 0.
	lastChildEntry, ok := trimTrailingEntry(session, "root", nil, nil, 0, resume)
	if !ok {
		t.Fatal("expected the child's remaining entry to be trimmed")
	}
	if !lastChildEntry.unrepresentable {
		t.Fatal("the child is the page's target and kept nothing back, so its drop must be offered for a skip")
	}
	// The production skip: advance to the entry's own position + 1, then name
	// it if the page can carry the sentence — which this tiny tree can.
	mintTrimContinuation(lastChildEntry, "root", lastChildEntry.index+1, nil, 0)
	skipTree := appwire.JobActivityTree{Root: *session}
	if err := explainSkippedEntry(&skipTree, lastChildEntry); err != nil {
		t.Fatalf("explain the skipped entry: %v", err)
	}
	skipped, err := decodeContinuation(child.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode child continuation after the skip: %v", err)
	}
	if skipped.ResumeIndex != 6 {
		t.Fatalf("child ResumeIndex after the skip = %d, want 6 (past j1's own entry 5, not past this page's index 0)", skipped.ResumeIndex)
	}
	if !strings.Contains(child.Branch.Error, "j1") {
		t.Fatalf("child branch error = %q, want it to name the skipped entry j1", child.Branch.Error)
	}

	// Now the root's own delegate entry: the root is not the session the
	// page resumed, so its mint carries no offset, and its drop is never
	// offered for a skip.
	rootEntry, ok := trimTrailingEntry(session, "root", nil, nil, 0, resume)
	if !ok {
		t.Fatal("expected the root's delegate entry to be trimmed")
	}
	if rootEntry.unrepresentable {
		t.Fatal("the root is not the page's target, so an entry alone there is not thereby unrenderable")
	}
	rootCont, err := decodeContinuation(session.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode root continuation: %v", err)
	}
	if rootCont.ResumeIndex != 0 {
		t.Fatalf("root ResumeIndex = %d, want 0 (the root rendered from its own top, and an entry alone in a session this page is not targeting is not thereby unrenderable)", rootCont.ResumeIndex)
	}
	if session.Branch.Error != "" {
		t.Fatalf("root branch error = %q, want none (only the page's own target may report an entry as too large)", session.Branch.Error)
	}
}

// TestCollectActivitySessionEpochs covers the helper trimTrailingEntry
// relies on to look up a session's own generations after projection has
// already flattened the internal snapshot tree to its wire shape (which
// carries none of its own): each session in the tree, nested arbitrarily
// deep, must map to ITS OWN pair, not an ancestor's. A live root sits above
// closed children with real generations, which is exactly when taking the
// root's would mint zeros for a token the resume checks against the child's.
func TestCollectActivitySessionEpochs(t *testing.T) {
	t.Parallel()
	grandchild := &SessionSnapshot{SessionID: "grandchild", JobsEpoch: 100, DelegatesEpoch: 3}
	child := &SessionSnapshot{
		SessionID: "child", JobsEpoch: 42, DelegatesEpoch: 9,
		Children: map[string]*SessionSnapshot{"grandchild": grandchild},
	}
	root := SessionSnapshot{
		SessionID: "root", JobsEpoch: 7,
		Children: map[string]*SessionSnapshot{"child": child},
	}
	got := collectSessionEpochs(root)
	want := map[string]sessionEpochs{
		"root":       {jobs: 7},
		"child":      {jobs: 42, delegates: 9},
		"grandchild": {jobs: 100, delegates: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("collectSessionEpochs = %+v, want %+v", got, want)
	}
}

// TestTrimActivityTrailingEntry_MintsTheTrimmedSessionsOwnDelegatesEpoch pins
// the half of that rule a live root depends on: the delegates generation a
// mint carries is the trimmed session's own, not the page root's. A live
// root's own is 0 while a closed child under it folds a real one, so taking
// the root's would mint a zero the resume then compares against the child's.
func TestTrimActivityTrailingEntry_MintsTheTrimmedSessionsOwnDelegatesEpoch(t *testing.T) {
	t.Parallel()
	session, child := activitySessionWithChildJobs("j1")
	// A live root: no generations of its own, above a child that has both.
	epochs := map[string]sessionEpochs{
		"root":  {},
		"child": {jobs: 42, delegates: 9},
	}
	if _, ok := trimTrailingEntry(session, "root", nil, epochs, 0, trimResume{}); !ok {
		t.Fatal("expected the child's trailing entry to be trimmed")
	}
	cont, err := decodeContinuation(child.Branch.Continuation, "root")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cont.JobsEpoch != 42 || cont.DelegatesEpoch != 9 {
		t.Fatalf("continuation generations = (%d, %d), want (42, 9) -- the child's own, not the live root's zeros", cont.JobsEpoch, cont.DelegatesEpoch)
	}
}

func TestEncodeActivityContinuation(t *testing.T) {
	t.Parallel()
	// A valid continuation round-trips.
	cont := Continuation{Version: continuationVersion, RootID: "root", SessionID: "root", Path: []string{"dlg_1"}}
	encoded := encodeContinuation(cont)
	if encoded == "" {
		t.Fatal("encoded continuation is empty")
	}
	decoded, err := decodeContinuation(encoded, "root")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(decoded.Path, cont.Path) || decoded.SessionID != cont.SessionID {
		t.Fatalf("round-trip mismatch: %+v", decoded)
	}
}

func TestDecodeActivityContinuation_Malformed(t *testing.T) {
	t.Parallel()
	// Empty token.
	if _, err := decodeContinuation("", "root"); err == nil {
		t.Fatal("empty token should error")
	}
	// Whitespace-only token.
	if _, err := decodeContinuation("   ", "root"); err == nil {
		t.Fatal("whitespace token should error")
	}
	// Missing root or session.
	bad := encodeContinuation(Continuation{Version: continuationVersion, RootID: "", SessionID: ""})
	if _, err := decodeContinuation(bad, ""); err == nil {
		t.Fatal("missing root/session should error")
	}
	// Invalid root token.
	badRoot := encodeContinuation(Continuation{Version: continuationVersion, RootID: "bad root!", SessionID: "root"})
	if _, err := decodeContinuation(badRoot, ""); err == nil {
		t.Fatal("invalid root token should error")
	}
	// Invalid session token.
	badSession := encodeContinuation(Continuation{Version: continuationVersion, RootID: "root", SessionID: "bad session!"})
	if _, err := decodeContinuation(badSession, ""); err == nil {
		t.Fatal("invalid session token should error")
	}
	// Invalid path hop.
	badHop := encodeContinuation(Continuation{Version: continuationVersion, RootID: "root", SessionID: "root", Path: []string{"bad hop!"}})
	if _, err := decodeContinuation(badHop, "root"); err == nil {
		t.Fatal("invalid path hop should error")
	}
}

func TestDecodeActivityContinuation_Validation(t *testing.T) {
	t.Parallel()
	valid := encodeContinuation(Continuation{Version: continuationVersion, RootID: "root", SessionID: "root", Path: []string{"dlg_1"}})
	if got, err := decodeContinuation(valid, "root"); err != nil || got.SessionID != "root" || !reflect.DeepEqual(got.Path, []string{"dlg_1"}) {
		t.Fatalf("decode valid=(%+v,%v)", got, err)
	}
	for _, token := range []string{
		strings.Repeat("a", 16*1024+1),
		"%%%",
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":99,"root":"root","session":"root"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":3,"root":"root","session":"root","path":["dlg_1","dlg_1"]}`)),
	} {
		if _, err := decodeContinuation(token, "root"); err == nil {
			t.Fatalf("invalid continuation accepted: %q", token)
		}
	}
}

// bumpFoldGeneration moves the fold cache's generation for path without
// changing a byte of what the journal says: the file is taken away, the given
// read observes it gone — which is what moves the generation — and the same
// content is written back.
//
// A restamped mtime would move it too, and for the wrong reason. Same length
// with a moved mtime is the cache's ambiguous case, and the probe cannot
// settle it: the recorded trailing bytes survive a restamp exactly as they
// survive a rewrite that happens to end the same way, so the cache takes a
// second stat, sees the length unchanged, and calls it a rewrite. A fixture
// built on that would be staging the cache's answer to an ambiguity rather
// than the deletion it means to stage.
func bumpFoldGeneration(t *testing.T, path string, observe func()) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
	observe()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("restore %s: %v", path, err)
	}
}

// TestMarkActivitySessionTruncated_ReportsTheSessionWhenThePathCannotBeNamed
// covers the mid-list cutoff's half of the path bound. It builds its path the
// same absolute way the size trim does, from the tree's root down, so a page
// resumed several hops deep can reach a length decodeContinuation
// refuses. A token nobody can submit is worse than none: the reader gets the
// session to request instead.
func TestMarkActivitySessionTruncated_ReportsTheSessionWhenThePathCannotBeNamed(t *testing.T) {
	t.Parallel()
	budget := newBoundedActivityBudget("root", time.Unix(10, 0).UTC(), 7)
	longest := make([]string, maxContinuationPathLength)
	for i := range longest {
		longest[i] = fmt.Sprintf("dlg_%d", i)
	}

	atLimit := appwire.JobActivitySession{SessionID: "deep"}
	markSessionTruncated(&atLimit, budget, "deep", longest, 3, sessionEpochs{})
	if !atLimit.Branch.Truncated || atLimit.Branch.Continuation == "" {
		t.Fatalf("a path exactly at the limit must still mint: truncated=%t continuation=%q", atLimit.Branch.Truncated, atLimit.Branch.Continuation)
	}
	if _, err := decodeContinuation(atLimit.Branch.Continuation, "root"); err != nil {
		t.Fatalf("the token minted at the limit does not decode: %v", err)
	}
	if len(atLimit.Diagnostics) != 0 {
		t.Fatalf("diagnostics %q on a session that minted a usable token, want none", atLimit.Diagnostics)
	}

	tooLong := appwire.JobActivitySession{SessionID: "deep"}
	markSessionTruncated(&tooLong, budget, "deep", append(longest, "dlg_one_too_many"), 3, sessionEpochs{})
	if !tooLong.Branch.Truncated {
		t.Fatal("a session cut off mid-list is truncated whether or not it can name a path back to itself")
	}
	if tooLong.Branch.Continuation != "" {
		t.Fatalf("continuation %q minted for a path of %d hops, which this service's own decoder refuses above %d", tooLong.Branch.Continuation, len(longest)+1, maxContinuationPathLength)
	}
	want := unreachableByPathDiagnostic("deep")
	if !slices.Contains(tooLong.Diagnostics, want) {
		t.Fatalf("diagnostics %q, want one of them to be %q", tooLong.Diagnostics, want)
	}
}

// TestDecodeActivityContinuation_RefusesAnEarlierFormatAsStale pins that a
// token minted by a build with different field meanings is refused as stale
// rather than decoded. The fields are checked one by one against what the
// tree reports now, so a token whose version stayed put while its fields
// changed meaning would be read as saying something it never said. Stale is
// the right shape because it is the answer the client already handles:
// restart pagination once.
func TestDecodeActivityContinuation_RefusesAnEarlierFormatAsStale(t *testing.T) {
	t.Parallel()
	legacy := encodeContinuation(Continuation{
		Version:     continuationVersion - 1,
		RootID:      "root",
		SessionID:   "root",
		ResumeIndex: 3,
	})
	_, err := decodeContinuation(legacy, "root")
	if err == nil {
		t.Fatalf("a version-%d token was accepted; its fields do not mean what this build reads them as", continuationVersion-1)
	}
	if !strings.Contains(err.Error(), "activity continuation is stale") {
		t.Fatalf("error %q, want the stale-continuation rejection the client restarts on", err)
	}
	if !strings.Contains(err.Error(), "restart pagination without a continuation") {
		t.Fatalf("error %q, want it to say what to do next", err)
	}

	current := encodeContinuation(Continuation{
		Version:     continuationVersion,
		RootID:      "root",
		SessionID:   "root",
		ResumeIndex: 3,
	})
	if _, err := decodeContinuation(current, "root"); err != nil {
		t.Fatalf("this build's own token does not decode: %v", err)
	}
}

// TestTrimActivityTreeToFit_EncodesThePageAHandfulOfTimes pins that trimming
// an oversized page costs a handful of whole-page encodes, not one per entry
// it drops. Each encode is the whole page - megabytes - so a trim that
// re-weighs the page after every drop is quadratic: a ~5MB page of small
// entries is hundreds of drops from fitting.
func TestTrimActivityTreeToFit_EncodesThePageAHandfulOfTimes(t *testing.T) {
	// Not parallel: this swaps the package's page encoder to count calls.
	const maxEncodes = 8
	encodes := 0
	original := encodeActivityTree
	encodeActivityTree = func(tree appwire.JobActivityTree) ([]byte, error) {
		encodes++
		if encodes > maxEncodes {
			return nil, fmt.Errorf("encoded the whole page %d times", encodes)
		}
		return original(tree)
	}
	t.Cleanup(func() { encodeActivityTree = original })

	description := strings.Repeat("x", 1000)
	entries := make([]appwire.JobActivityEntry, 0, 5000)
	for i := range 5000 {
		entries = append(entries, appwire.JobActivityEntry{
			Kind: "shell",
			Job:  new(appwire.JobActivityJob{JobID: fmt.Sprintf("job_%04d", i), Description: description, Status: "completed", Terminal: true}),
		})
	}
	tree := appwire.JobActivityTree{Root: appwire.JobActivitySession{SessionID: "root", Ref: "local:root", Entries: entries}}

	got, err := trimTreeToFit(tree, "root", nil, 0, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxEncodedBytes {
		t.Fatalf("trimmed page is %d bytes, over the %d-byte limit", len(raw), MaxEncodedBytes)
	}
	if !got.Root.Branch.Truncated || len(got.Root.Entries) >= len(entries) {
		t.Fatalf("truncated = %v with %d of %d entries, want a trimmed page", got.Root.Branch.Truncated, len(got.Root.Entries), len(entries))
	}
}

// TestTrimActivityTreeToFit_SkippedMeasurementsLandOnTheSamePage pins that
// skipping measurements changes the trim's cost and nothing else: on every
// page shape, trimming with them lands on exactly the page that measuring
// after every drop does - the same entries, tokens, counts and errors. The
// shapes cover nested delegates, a resumed page's ancestor chain, pages just
// over the limit and far over it, and an entry no page can carry.
func TestTrimActivityTreeToFit_SkippedMeasurementsLandOnTheSamePage(t *testing.T) {
	// Not parallel: this swaps the package's trim slack. The reference trim
	// weighs a ~5MB page after every drop, which is minutes under -race; the
	// property is sequential logic, which the plain run covers.
	if testRaceEnabled() {
		t.Skip("the measure-every-drop reference is too slow under -race; covered by the plain run")
	}
	for seed := range uint64(12) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			tree, resume := oversizedActivityTreeFixture(seed)
			fast, err := trimTreeToFit(tree, "root", nil, 7, resume)
			if err != nil {
				t.Fatal(err)
			}

			original := activityTrimSlack
			activityTrimSlack = func(*appwire.JobActivitySession) int { return math.MaxInt / 2 }
			defer func() { activityTrimSlack = original }()
			tree, resume = oversizedActivityTreeFixture(seed)
			measured, err := trimTreeToFit(tree, "root", nil, 7, resume)
			if err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(fast, measured) {
				fastRaw, _ := json.Marshal(fast)
				measuredRaw, _ := json.Marshal(measured)
				t.Fatalf("skipping measurements changed the page: %d entries, %d bytes; measuring every drop gave %d entries, %d bytes", len(fast.Root.Entries), len(fastRaw), len(measured.Root.Entries), len(measuredRaw))
			}
		})
	}
}

// oversizedActivityTreeFixture builds one pseudo-random page over the size
// limit, fresh on every call: the trim rewrites nested sessions in place, so
// two trims compared must not share one.
func oversizedActivityTreeFixture(seed uint64) (appwire.JobActivityTree, trimResume) {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	text := func(n int) string { return strings.Repeat(string(rune('a'+rng.IntN(26))), n) }
	// Sizes: mostly small, some medium, now and then one no page can carry.
	entrySize := func() int {
		switch r := rng.IntN(100); {
		case r < 70:
			return 200 + rng.IntN(4_000)
		case r < 97:
			return 20_000 + rng.IntN(200_000)
		default:
			return MaxEncodedBytes + rng.IntN(1_000)
		}
	}
	nextJob := 0
	var session func(id string, budget, depth int) *appwire.JobActivitySession
	session = func(id string, budget, depth int) *appwire.JobActivitySession {
		s := &appwire.JobActivitySession{SessionID: id, Ref: "local:" + id, Label: "session " + id, Entries: []appwire.JobActivityEntry{}}
		for used := 0; used < budget; {
			if depth < 2 && rng.IntN(12) == 0 {
				childBudget := min(budget-used, 200_000+rng.IntN(1_500_000))
				child := session(fmt.Sprintf("%s.%d", id, len(s.Entries)), childBudget, depth+1)
				s.Entries = append(s.Entries, appwire.JobActivityEntry{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{
					DelegateID: "dlg_" + child.SessionID, ChildSessionID: child.SessionID, ChildRef: child.Ref,
					Task: text(rng.IntN(2_000)), Child: child,
				}})
				used += childBudget
				continue
			}
			size := entrySize()
			s.Entries = append(s.Entries, appwire.JobActivityEntry{Kind: "shell", Job: &appwire.JobActivityJob{
				JobID: fmt.Sprintf("job_%05d", nextJob), Description: text(size), Status: "completed", Terminal: true,
			}})
			nextJob++
			used += size
		}
		return s
	}
	// Just over the limit, or far over it.
	budget := MaxEncodedBytes + []int{8_000, 300_000, 2_000_000}[rng.IntN(3)]
	root := session("root", budget, 0)
	resume := trimResume{}
	if rng.IntN(3) == 0 {
		// A resumed page: root is the ancestor chain, whose trailing delegate
		// carries the page's own target and long prose the trim can shrink.
		target := session("target", budget, 1)
		root = &appwire.JobActivitySession{SessionID: "root", Ref: "local:root", Label: "root", Entries: []appwire.JobActivityEntry{
			{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{
				DelegateID: "dlg_target", ChildSessionID: "target", ChildRef: "local:target",
				Mandate: text(40_000), Task: text(40_000), Description: text(40_000), Child: target,
			}},
		}}
		resume = trimResume{depth: 1, index: rng.IntN(500)}
	}
	return appwire.JobActivityTree{Revision: 7, Root: *root}, resume
}

// TestActivityTrimSlackBoundsEveryLaterPage pins the bound the trim skips
// measurements on: from any measurement, however many entries are dropped
// next, the page never encodes smaller than that measurement less its slack
// less the entries dropped (and a comma each). Counts and continuation
// positions crossing a digit boundary (1000 -> 999) are where a page shrinks
// by more than its entries, so the walk crosses them.
func TestActivityTrimSlackBoundsEveryLaterPage(t *testing.T) {
	t.Parallel()
	entries := make([]appwire.JobActivityEntry, 0, 1_050)
	for i := range 1_050 {
		entries = append(entries, appwire.JobActivityEntry{Kind: "shell", Job: new(appwire.JobActivityJob{
			JobID: fmt.Sprintf("job_%d", i), Status: "completed", Terminal: true,
		})})
	}
	child := &appwire.JobActivitySession{SessionID: "child", Ref: "local:child", Entries: slices.Clone(entries[:120])}
	tree := appwire.JobActivityTree{Revision: 7, Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root",
		Entries: append(entries, appwire.JobActivityEntry{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{
			DelegateID: "dlg_child", ChildSessionID: "child", ChildRef: "local:child", Child: child,
		}}),
	}}
	resume := trimResume{index: 995}

	type point struct{ size, slack, droppedSince int }
	var points []point
	for {
		recomputeSession(&tree.Root)
		raw, err := json.Marshal(tree)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range points {
			if bound := p.size - p.slack - p.droppedSince; len(raw) < bound {
				t.Fatalf("page encodes to %d bytes, under the bound %d from a %d-byte measurement with slack %d and %d bytes dropped since", len(raw), bound, p.size, p.slack, p.droppedSince)
			}
		}
		points = append(points, point{size: len(raw), slack: activityTrimSlack(&tree.Root)})
		dropped, ok := trimTrailingEntry(&tree.Root, "root", nil, nil, 7, resume)
		if !ok {
			break
		}
		entry, err := json.Marshal(dropped.entry)
		if err != nil {
			t.Fatal(err)
		}
		for i := range points {
			points[i].droppedSince += len(entry) + 1
		}
	}
	if len(points) < 1_000 {
		t.Fatalf("walked %d pages, want the whole tree", len(points))
	}
}

// TestTrimActivityTreeToFit_WeighsThePageAfterAnEntryNoPageCarries pins that
// a drop the trim has already weighed exactly is the new baseline. A resumed
// page's target holds one entry no page can carry; dropping it leaves the
// page still over, and dropping the target's delegate then makes it fit. The
// trim stops there: the root's own entry stays.
func TestTrimActivityTreeToFit_WeighsThePageAfterAnEntryNoPageCarries(t *testing.T) {
	t.Parallel()
	target := &appwire.JobActivitySession{SessionID: "target", Ref: "local:target", Entries: []appwire.JobActivityEntry{
		{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "job_huge", Description: strings.Repeat("h", MaxEncodedBytes+(1<<20))})},
	}}
	tree := appwire.JobActivityTree{Revision: 7, Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root",
		// The fixed part: the page sits 50KB under the limit with only the
		// root's own entry, 30KB over it with the (emptied) delegate too.
		Label: strings.Repeat("p", MaxEncodedBytes-100_000),
		Entries: []appwire.JobActivityEntry{
			{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "job_keep", Description: strings.Repeat("k", 50_000)})},
			{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{
				DelegateID: "dlg_target", ChildSessionID: "target", ChildRef: "local:" + strings.Repeat("r", 80_000), Child: target,
			}},
		},
	}}

	got, err := trimTreeToFit(tree, "root", nil, 7, trimResume{depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, entry := range got.Root.Entries {
		kept = append(kept, entryRef(entry))
	}
	if !slices.Equal(kept, []string{`job "job_keep"`}) {
		t.Fatalf("root entries = %v, want only job_keep: the page fits once the delegate is dropped", kept)
	}
}

// TestTrimActivityTreeToFit_CountsWhatAReplacedTokenGivesBack pins that the
// trim's bound includes more than the entries it drops. A page can arrive
// already carrying a continuation (projection's own, for a deeper path), and
// the first drop replaces it with the trim's shorter one, so that drop can
// shrink the page by far more than its entry. Here it takes the page from
// 1,000 bytes over the limit to under it: exactly one entry goes.
func TestTrimActivityTreeToFit_CountsWhatAReplacedTokenGivesBack(t *testing.T) {
	t.Parallel()
	build := func(label int) appwire.JobActivityTree {
		entries := make([]appwire.JobActivityEntry, 0, 40)
		for i := range 40 {
			entries = append(entries, appwire.JobActivityEntry{Kind: "shell", Job: new(appwire.JobActivityJob{
				JobID: fmt.Sprintf("job_%02d", i), Status: "completed", Terminal: true,
			})})
		}
		tree := appwire.JobActivityTree{Revision: 7, Root: appwire.JobActivitySession{
			SessionID: "root", Ref: "local:root", Label: strings.Repeat("p", label), Entries: entries,
		}}
		tree.Root.Branch.Truncated = true
		tree.Root.Branch.Continuation = strings.Repeat("c", 5_000)
		recomputeSession(&tree.Root)
		return tree
	}
	base, err := json.Marshal(build(0))
	if err != nil {
		t.Fatal(err)
	}
	tree := build(MaxEncodedBytes + 1_000 - len(base))

	got, err := trimTreeToFit(tree, "root", nil, 7, trimResume{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Root.Entries) != 39 {
		t.Fatalf("kept %d of 40 entries, want 39: one drop replaces the 5,000-byte token and the page fits", len(got.Root.Entries))
	}
}

// TestValidateActivityRootRef_ProjectBoundary covers the projectID != "" path.
func TestValidateActivityRootRef_ProjectBoundary(t *testing.T) {
	t.Parallel()
	ref := "proj:projX:sess"
	err := ValidateRootRef(ref, "sess")
	if err == nil {
		t.Fatal("expected error for project boundary crossing")
	}
}

// TestValidateActivityRootRef_SessionMismatch covers the sessionID mismatch
// path.
func TestValidateActivityRootRef_SessionMismatch(t *testing.T) {
	t.Parallel()
	ref := bucketref.RefFor("", "other")
	err := ValidateRootRef(ref, "sess")
	if err == nil {
		t.Fatal("expected error for session mismatch")
	}
}

// TestLoadSessionJobActivityTree_BadRef covers the top-level ref validation
// error.
func TestLoadSessionJobActivityTree_BadRef(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	_, err := testLoadJobActivityTree(context.Background(), stateDir, "sess", appwire.JobsListParams{Ref: ":::"})
	if err == nil {
		t.Fatal("expected error for bad ref")
	}
}

// TestLoadHistoricalActivityBase_RequiredChildMissing covers the required=true
// path when the jobs file doesn't exist.
func TestLoadHistoricalActivityBase_RequiredChildMissing(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "missingchild"
	savePastActivityMeta(t, stateDir, sessionID, "Missing")
	_, err := testLoadHistoricalBase(stateDir, sessionID, true, testNewHistoricalCache(context.Background(), ""))
	if err == nil {
		t.Fatal("expected error for required missing child session")
	}
}

// TestLoadHistoricalActivityBase_StatError covers the non-NotExist stat error
// path by making the jobs directory a regular file so the stat
// fails with a non-IsNotExist error.
func TestLoadHistoricalActivityBase_StatError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "staterrchild"
	savePastActivityMeta(t, stateDir, sessionID, "StatErr")
	// Create a file at the jobs.jsonl path's parent directory location,
	// then replace the directory with a file so Stat fails.
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "jobs.jsonl")
	// Create the directory structure first.
	if err := os.MkdirAll(filepath.Dir(jobsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Replace the directory with a file so that Stat on jobs.jsonl fails
	// because the parent is not a directory.
	_ = os.Remove(filepath.Dir(jobsPath))
	if err := os.WriteFile(filepath.Dir(jobsPath), []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := testLoadHistoricalBase(stateDir, sessionID, false, testNewHistoricalCache(context.Background(), ""))
	// The blocked directory would also hold the delegate journal, so an error
	// alone does not say the job journal's own failure surfaced.
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != jobsPath {
		t.Fatalf("err = %v, want a path error naming %s", err, jobsPath)
	}
}

// TestLoadHistoricalActivityBase_ReadEventsError covers the jobstore.ReadEvents
// error path by writing a malformed jobs.jsonl.
func TestLoadHistoricalActivityBase_ReadEventsError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "readerrchild"
	savePastActivityMeta(t, stateDir, sessionID, "ReadErr")
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(jobsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Write malformed content that will fail ReadEvents.
	if err := os.WriteFile(jobsPath, []byte("not valid jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := testLoadHistoricalBase(stateDir, sessionID, false, testNewHistoricalCache(context.Background(), ""))
	if err == nil {
		t.Fatal("expected error for malformed jobs.jsonl")
	}
}

// TestLoadHistoricalActivityBase_StableActivityReadError covers the
// delegatestore.ReadEventsWithDiagnostics error in testLoadHistoricalStableActivity
// by writing a malformed delegates.jsonl.
func TestLoadHistoricalActivityBase_StableActivityReadError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "stablereaderr"
	savePastActivityMeta(t, stateDir, sessionID, "StableReadErr")
	writeOneHistoricalJob(t, stateDir, sessionID)
	// Write a malformed delegates.jsonl at the root session's jobs dir.
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlgPath, []byte("not valid jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := testLoadHistoricalBase(stateDir, sessionID, false, testNewHistoricalCache(context.Background(), ""))
	if err == nil {
		t.Fatal("expected error for malformed delegates.jsonl")
	}
}

// TestLoadHistoricalActivityBase_StableActivityFoldError covers the
// delegatestore.Fold error in testLoadHistoricalStableActivity
// by writing a delegates.jsonl with an orphan event that fails folding.
func TestLoadHistoricalActivityBase_StableActivityFoldError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "stablefolderr"
	savePastActivityMeta(t, stateDir, sessionID, "StableFoldErr")
	writeOneHistoricalJob(t, stateDir, sessionID)
	// Write a delegates.jsonl with a valid version header but an orphan
	// finished event that will fail Fold.
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Write a valid header + a batch with an orphan event.
	raw := []byte("{\"version\":1}\n{\"events\":[{\"kind\":\"delegate_run_finished\",\"delegate_id\":\"dlg_orphan\",\"run_finished\":{\"generation\":1,\"outcome\":{\"status\":\"completed\"}}}]\n")
	if err := os.WriteFile(dlgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := testLoadHistoricalBase(stateDir, sessionID, false, testNewHistoricalCache(context.Background(), ""))
	if err == nil {
		t.Fatal("expected fold error for orphan delegate event")
	}
}

// TestLoadHistoricalStableActivityWithAttention_ReadError covers the
// ReadEventsWithDiagnostics error in the WithAttention variant.
func TestLoadHistoricalStableActivityWithAttention_ReadError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "attnreaderr"
	// Write malformed delegates.jsonl.
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlgPath, []byte("not valid jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
	if err == nil {
		t.Fatal("expected error for malformed delegates.jsonl")
	}
}

// TestLoadHistoricalStableActivityWithAttention_FoldError covers the Fold
// error in the WithAttention variant.
func TestLoadHistoricalStableActivityWithAttention_FoldError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "attnfolderr"
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\"version\":1}\n{\"events\":[{\"kind\":\"delegate_run_finished\",\"delegate_id\":\"dlg_orphan\",\"run_finished\":{\"generation\":1,\"outcome\":{\"status\":\"completed\"}}}]\n")
	if err := os.WriteFile(dlgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
	if err == nil {
		t.Fatal("expected fold error for orphan delegate event")
	}
}

// TestLoadHistoricalStableActivityWithAttention_SkipNonMatching covers the
// continue path for non-matching delegates.
func TestLoadHistoricalStableActivityWithAttention_SkipNonMatching(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "attnskiproot"
	otherID := "attnskipother"
	// Create delegates owned by a different session.
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(otherID, "childskip", "skip me"))
	rows, _, err := testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The delegate is owned by otherID, not rootID, so it should be skipped.
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows, got %d: %+v", len(rows), rows)
	}
}

// TestLoadHistoricalStableActivityWithAttention_UsesBoundedScan asserts
// testLoadStableWithAttention -- reachable from the hub's
// ThreadRead RPC via LoadSessionDelegateStatus -- reads delegates.jsonl
// through testScanDelegate (delegatestore.ScanEventsFrom, ctx-aware
// and, via testDelegateFoldCache, incremental), never the raw,
// context-blind ReadEventsWithDiagnostics, and reads it exactly once per
// call.
func TestLoadHistoricalStableActivityWithAttention_UsesBoundedScan(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "attnbounded"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "childattnbounded", "task"))

	var calls int32
	original := testScanDelegate
	testScanDelegate = func(ctx context.Context, path string, fromOffset int64, limits delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		atomic.AddInt32(&calls, 1)
		return original(ctx, path, fromOffset, limits)
	}
	defer func() { testScanDelegate = original }()

	rows, _, err := testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if calls != 1 {
		t.Fatalf("testScanDelegate called %d times, want 1", calls)
	}
}

// TestLoadHistoricalStableActivityWithAttention_RespectsCancellation covers
// the ctx half of the same finding: a canceled context must stop the scan
// rather than being silently ignored the way the unbounded
// context.Background()-only read was.
func TestLoadHistoricalStableActivityWithAttention_RespectsCancellation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "attncancel"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "childattncancel", "task"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := testLoadStableWithAttention(ctx, stateDir, rootID, rootID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// TestLoadHistoricalStableActivityWithAttention_ChecksCancellationDuringAttentionLoop
// asserts the attention-status loop that runs AFTER the delegate-journal
// scan also checks ctx: unlike TestLoadHistoricalStableActivityWithAttention_UsesBoundedScan
// above (which cancels before the call even starts, so it only proves the
// delegate-journal scan itself is ctx-aware), this proves the loop can
// read one transcript file per eligible delegate, so a root with many
// delegates must still stop promptly on cancellation rather than working
// through all of them. All 30 delegate-created events here land in a
// single AppendBatch call, so they occupy one journal batch line (a
// handful of ctx checks total to scan, regardless of delegate count) —
// allow is set well past that fixed scan cost but far short of 30 loop
// iterations, so cancellation is guaranteed to land inside the attention
// loop, not the scan.
func TestLoadHistoricalStableActivityWithAttention_ChecksCancellationDuringAttentionLoop(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "attnloopcancel"
	const delegateCount = 30
	descriptors := make([]delegatestore.Descriptor, delegateCount)
	for i := range descriptors {
		descriptors[i] = pastStableDescriptor(rootID, fmt.Sprintf("childattnloopcancel%d", i), "task")
	}
	writePastDelegates(t, stateDir, rootID, descriptors...)
	ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: 10}

	_, _, err := testLoadStableWithAttention(ctx, stateDir, rootID, rootID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// TestLoadHistoricalStableActivityWithAttention_TornTailDiagnostic covers the
// torn tail diagnostic path in the WithAttention variant.
func TestLoadHistoricalStableActivityWithAttention_TornTailDiagnostic(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "attntorntail"
	childID := "childtorntail"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, childID, "torn"))
	// Append an unterminated batch to the delegates.jsonl to trigger torn tail.
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")
	f, err := os.OpenFile(dlgPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"events":[{"kind`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	_, diags, err := testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Contains(diags, "delegate_journal_torn_tail: ignored unterminated trailing batch") {
		t.Fatalf("expected torn tail diagnostic, got %v", diags)
	}
}

// TestLoadSessionJobActivityTree_ContinuationError covers the continuation
// path error when buildFullSnapshot fails.
func TestLoadSessionJobActivityTree_ContinuationError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "continuerr"
	// Set up minimal state so the initial snapshot loads but the continuation
	// build fails. We need a valid root with meta but no jobs file.
	savePastActivityMeta(t, stateDir, rootID, "Root")
	// Call with a continuation param — buildFullSnapshot will try to
	// load the root's jobs and fail because there's no delegates.jsonl.
	_, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: "some/continuation"})
	if err == nil {
		t.Fatalf("testLoadJobActivityTree with continuation: expected error, got nil")
	}
}

// A session with neither jobs nor delegates still reports the tree revision its
// own metadata records.
func TestLoadSessionJobActivityTree_EmptySessionReportsItsRevision(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "emptyrootrev"
	savePastActivityMetaWithTreeRevision(t, stateDir, rootID, "EmptyRoot", "", 7)
	tree, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tree.Revision != 7 || len(tree.Root.Entries) != 0 {
		t.Fatalf("tree = revision %d with %d entries, want revision 7 and none", tree.Revision, len(tree.Root.Entries))
	}
}

// TestLoadHistoricalStableActivity_TornTailDiagnostic covers the torn tail
// diagnostic path in the base variant.
func TestLoadHistoricalStableActivity_TornTailDiagnostic(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "basetorntail"
	childID := "childbasetorn"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, childID, "torn"))
	// Append an unterminated batch to trigger torn tail.
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")
	f, err := os.OpenFile(dlgPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"events":[{"kind`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	_, _, diags, err := testLoadHistoricalStableActivity(testNewHistoricalCache(context.Background(), ""), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Contains(diags, "delegate_journal_torn_tail: ignored unterminated trailing batch") {
		t.Fatalf("expected torn tail diagnostic, got %v", diags)
	}
}

func TestLoadHistoricalStableActivity_ReturnsADelegateRow(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "nilaggroot"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "childnilagg", "nil test"))
	rows, _, _, err := testLoadHistoricalStableActivity(testNewHistoricalCache(context.Background(), ""), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
}

// TestLoadHistoricalStableActivityWithAttention_AttentionTranscriptError
// covers the delivery.DelegateTranscriptPathFromRef error in the WithAttention variant.
func TestLoadHistoricalStableActivityWithAttention_AttentionTranscriptError(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "attnreferr"
	childID := "childattnref"
	// Create a delegate with a bad transcript ref so
	// delivery.DelegateTranscriptPathFromRef fails.
	dlgPath := filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := delegatestore.Open(dlgPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Create a delegate with a bad transcript ref.
	desc := pastStableDescriptor(rootID, childID, "bad ref")
	desc.TranscriptRef = "proj:projX:sessionY"
	_, _, err = store.AppendBatch(state, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: "dlg_" + childID,
			Created:    &delegatestore.DelegateCreated{Descriptor: desc},
		},
	})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schema.SessionTranscriptPath(stateDir, childID), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	_, _, err = testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
	// Following the ref would look for a transcript that does not exist.
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want the ref into another project refused", err)
	}
}

// TestLoadSessionJobActivityTree_PaginatesWithNoJobJournal pins that a
// session with no jobs.jsonl at all can still be paged to the end. Its
// delegates are entries like any other, and a page that trims them has to
// hand back something the next request can use; refusing to mint over the
// absent journal leaves everything past the first page unreachable forever,
// since the journal is never going to appear.
func TestLoadSessionJobActivityTree_PaginatesWithNoJobJournal(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "nojobsroot"
	_, want := seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)

	walkActivityDelegatesToExhaustion(t, stateDir, rootID, want)
}

// walkActivityDelegatesToExhaustion follows rootID's continuations until a
// page mints none, and fails unless every delegate in want was delivered.
func walkActivityDelegatesToExhaustion(t *testing.T, stateDir, rootID string, want []string) {
	t.Helper()
	delivered := map[string]bool{}
	continuation := ""
	for page := 1; ; page++ {
		if page > 8 {
			t.Fatalf("walked %d pages without exhausting the tree; delivered %d of %d delegates", page, len(delivered), len(want))
		}
		tree, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: continuation})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, entry := range tree.Root.Entries {
			if entry.Delegate != nil {
				delivered[entry.Delegate.DelegateID] = true
			}
		}
		next := tree.Root.Branch.Continuation
		if next == "" {
			if tree.Root.Branch.Truncated {
				t.Fatalf("page %d is truncated but minted no continuation; diagnostics %q", page, tree.Root.Diagnostics)
			}
			break
		}
		if next == continuation {
			t.Fatalf("page %d re-minted the continuation it was loaded with", page)
		}
		continuation = next
	}
	for _, id := range want {
		if !delivered[id] {
			t.Fatalf("delegate %q was never delivered across the walk", id)
		}
	}
}

// TestLoadSessionJobActivityTree_PaginatesAfterTheJobJournalIsDeleted pins
// that a journal disappearing leaves the rest of the tree reachable. The
// fold cache records a deletion by advancing the path's generation, and
// advancing it again on every later look would refuse each page's own
// continuation on the request that carries it: the walk would never move
// past page two, and the delegates would be unreachable for good.
func TestLoadSessionJobActivityTree_PaginatesAfterTheJobJournalIsDeleted(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "deletedjobsroot"
	rootJobsPath, want := seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
	started := time.Unix(900, 0).UTC()
	writeTestJobLog(t, stateDir, rootID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root_a",
		Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
	})
	// Fold the journal while it is there, so its deletion is something the
	// cache has to record rather than a path it never knew.
	if _, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{}); err != nil {
		t.Fatalf("warm the fold: %v", err)
	}
	if err := os.Remove(rootJobsPath); err != nil {
		t.Fatal(err)
	}

	walkActivityDelegatesToExhaustion(t, stateDir, rootID, want)
}

// TestLoadSessionJobActivityTree_RefusesWhenJournalPresenceChanges pins what
// a generation cannot say. An absent journal reports 0 and a journal folded
// for the first time reports 0, so presence travels in the token beside the
// generations and is compared the same way: a journal that appeared, or one
// that went away, moves the entries the position counts against.
func TestLoadSessionJobActivityTree_RefusesWhenJournalPresenceChanges(t *testing.T) {
	t.Parallel()
	t.Run("job journal appears after the mint", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := "appearsroot"
		rootJobsPath, _ := seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
		token := firstActivityContinuation(t, stateDir, rootID)

		started := time.Unix(900, 0).UTC()
		writeTestJobLog(t, stateDir, rootID, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root_a",
			Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
		})
		if _, err := os.Stat(rootJobsPath); err != nil {
			t.Fatalf("stat %s: %v, want the journal present now", rootJobsPath, err)
		}
		if _, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
			t.Fatal("resumed a token minted before the job journal existed; its position counts delegates only, and jobs now render ahead of them")
		}
	})

	t.Run("job journal goes away after the mint", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := "vanishesroot"
		rootJobsPath, _ := seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
		started := time.Unix(900, 0).UTC()
		writeTestJobLog(t, stateDir, rootID, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root_a",
			Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
		})
		token := firstActivityContinuation(t, stateDir, rootID)

		if err := os.Remove(rootJobsPath); err != nil {
			t.Fatal(err)
		}
		if _, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
			t.Fatal("resumed a token whose job journal has been deleted; the entries its position counts are gone with it")
		}
	})

	t.Run("delegate journal goes away after the mint", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := "dlgvanishesroot"
		seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
		token := firstActivityContinuation(t, stateDir, rootID)

		if err := os.Remove(filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")); err != nil {
			t.Fatal(err)
		}
		if _, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
			t.Fatal("resumed a token whose delegate journal has been deleted; every entry its position counts came from that journal")
		}
	})
}

// firstActivityContinuation returns the continuation the first, unpaged
// request for rootID mints, failing the test when there is none.
func firstActivityContinuation(t *testing.T, stateDir, rootID string) string {
	t.Helper()
	tree, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if tree.Root.Branch.Continuation == "" {
		t.Fatalf("the first page minted no continuation; truncated=%t diagnostics=%q", tree.Root.Branch.Truncated, tree.Root.Diagnostics)
	}
	return tree.Root.Branch.Continuation
}

// TestLoadSessionJobActivityTree_RefusesAResumeAfterTheDelegateJournalBecomesUnreadable
// pins what the degraded read may and may not claim. A delegate journal with
// a line no scanner will read is contained rather than fatal: the page is
// served with an empty delegate set and a diagnostic. But the generation it
// reports for that journal is invented — it read nothing — and reporting 0
// makes it indistinguishable from a journal folded once and never rewritten,
// so a continuation minted while the journal was readable is accepted against
// a page whose delegate list is now empty, and its position counts entries
// that are not there.
func TestLoadSessionJobActivityTree_RefusesAResumeAfterTheDelegateJournalBecomesUnreadable(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "unreadabledlgroot"
	seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
	token := firstActivityContinuation(t, stateDir, rootID)
	cont, err := decodeContinuation(token, rootID)
	if err != nil {
		t.Fatalf("decode the minted token: %v", err)
	}
	if cont.DelegatesEpoch != 0 {
		t.Fatalf("minted delegates generation %d, want 0 -- this test is about a token that cannot be told apart from the degraded read's invented 0", cont.DelegatesEpoch)
	}

	// Something lands in the journal that the scanner refuses. The appended
	// bytes are what make the fold look again; the scan override is what
	// makes that look fail, standing in for a line past the reader's cap
	// without writing one.
	delegatesPath := filepath.Join(schema.SessionWorkDir(stateDir, rootID), "delegates.jsonl")
	f, err := os.OpenFile(delegatesPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"unreadable\":true}\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	original := testScanDelegate
	testScanDelegate = func(context.Context, string, int64, delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		return nil, 0, delegatestore.ReadDiagnostics{}, fmt.Errorf("delegates.jsonl line 13: %w", delegatestore.ErrLineTooLong)
	}
	defer func() { testScanDelegate = original }()

	// The contained read still serves a page.
	degraded, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("a page over an unreadable delegate journal must still be served: %v", err)
	}
	found := false
	for _, diagnostic := range degraded.Root.Diagnostics {
		if strings.Contains(diagnostic, "delegate_journal_line_too_long") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics %q, want one naming the unreadable journal", degraded.Root.Diagnostics)
	}

	// The resume is not.
	if _, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
		t.Fatal("resumed a token minted while the delegate journal was readable; the page it resumes into has no delegates at all, so its position counts entries that are not there")
	}
}

// TestLoadSessionJobActivityTree_PagesWithAnUnreadableDelegateJournal pins
// that a session whose delegate journal cannot be read still pages to the
// end. The unreadable state is stable — nothing is going to repair that
// journal between two requests — so it is not a reason to refuse a resume,
// and a mint that forgets to record it hands out a token this build then
// refuses forever. The work-unit cutoff is the mint site the trim does not
// exercise, so the fixture drives it: more shell jobs than the budget
// renders.
func TestLoadSessionJobActivityTree_PagesWithAnUnreadableDelegateJournal(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "unreadablepagingroot"
	started := time.Unix(1200, 0).UTC()
	const jobCount = MaxWorkUnits + 120
	events := make([]jobstore.Event, 0, jobCount)
	for i := range jobCount {
		ts := started.Add(time.Duration(i) * time.Second)
		events = append(events, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: ts, JobID: fmt.Sprintf("job_%04d", i),
			Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &ts,
		})
	}
	writeTestJobLog(t, stateDir, rootID, events...)
	savePastActivityMeta(t, stateDir, rootID, "Root")
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "unreadablepagingchild", "task"))
	savePastActivityMetaWithTreeRevision(t, stateDir, "unreadablepagingchild", "Child", rootID, 0)

	// Unreadable before the first page is built, and still unreadable when
	// the next one asks: the state never changes across this walk.
	original := testScanDelegate
	testScanDelegate = func(context.Context, string, int64, delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		return nil, 0, delegatestore.ReadDiagnostics{}, fmt.Errorf("delegates.jsonl line 1: %w", delegatestore.ErrLineTooLong)
	}
	defer func() { testScanDelegate = original }()

	delivered := map[string]bool{}
	continuation := ""
	for page := 1; ; page++ {
		if page > 6 {
			t.Fatalf("walked %d pages without exhausting the tree; delivered %d of %d jobs", page, len(delivered), jobCount)
		}
		tree, err := testLoadJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: continuation})
		if err != nil {
			t.Fatalf("page %d: %v -- the delegate journal was unreadable when this token was minted and is unreadable still, so nothing about it changed", page, err)
		}
		for _, entry := range tree.Root.Entries {
			if entry.Job != nil {
				delivered[entry.Job.JobID] = true
			}
		}
		next := tree.Root.Branch.Continuation
		if next == "" {
			if tree.Root.Branch.Truncated {
				t.Fatalf("page %d is truncated but minted no continuation; diagnostics %q", page, tree.Root.Diagnostics)
			}
			break
		}
		if next == continuation {
			t.Fatalf("page %d re-minted the continuation it was loaded with", page)
		}
		continuation = next
	}
	if len(delivered) != jobCount {
		t.Fatalf("delivered %d jobs across the walk, want %d", len(delivered), jobCount)
	}
}

// The historical status must read pending attention from the journal, not from
// the child transcript alone: a child delegate's transcript keeps a report's
// rendered message after the journal resolved it, so the transcript read would
// report a settled report as owed forever. A row the journal never carried is
// still a pre-upgrade row and still reads owed.
func TestLoadHistoricalStableActivityWithAttention_JournalResolutionWinsOverTranscript(t *testing.T) {
	t.Parallel()
	const (
		rootID      = "attnresolvedroot"
		childID     = "childattnresolved"
		delegateID  = "dlg_attnresolved"
		presentedID = "delegate:presented"
		legacyID    = "delegate:legacy-pending"
	)
	run := func(t *testing.T, attentionID string, journal []delegatestore.Event) map[string]AttentionEntry {
		t.Helper()
		stateDir := t.TempDir()
		writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, childID, "task"))
		appendDelegateAttentionTurn(t, schema.SessionTranscriptPath(stateDir, childID), childID, attentionID)
		appendPastDelegateEvents(t, stateDir, rootID, journal...)
		rows, _, err := testLoadStableWithAttention(context.Background(), stateDir, rootID, rootID)
		if err != nil {
			t.Fatalf("load historical activity: %v", err)
		}
		return rows
	}
	attentionEvent := func(kind delegatestore.EventKind) delegatestore.Event {
		event := delegatestore.Event{Kind: kind, TS: time.Unix(10, 0).UTC(), DelegateID: delegateID}
		switch kind {
		case delegatestore.EventDelegateAttentionQueued:
			event.AttentionQueued = &delegatestore.AttentionQueued{AttentionID: presentedID, Committed: true}
		case delegatestore.EventDelegateAttentionResolved:
			event.AttentionResolved = &delegatestore.AttentionResolved{AttentionID: presentedID}
		}
		return event
	}

	t.Run("journal resolved", func(t *testing.T) {
		t.Parallel()
		rows := run(t, presentedID, []delegatestore.Event{
			attentionEvent(delegatestore.EventDelegateAttentionQueued),
			attentionEvent(delegatestore.EventDelegateAttentionResolved),
		})
		row, ok := rows[delegateID]
		if !ok {
			t.Fatalf("delegate row missing from %v", rows)
		}
		if row.NeedsAttention {
			t.Fatal("a journal-resolved report still read as owed attention")
		}
	})

	t.Run("legacy unjournaled", func(t *testing.T) {
		t.Parallel()
		rows := run(t, legacyID, nil)
		row, ok := rows[delegateID]
		if !ok {
			t.Fatalf("delegate row missing from %v", rows)
		}
		if !row.NeedsAttention {
			t.Fatal("a genuinely unjournaled transcript row read as quiet")
		}
	})
}

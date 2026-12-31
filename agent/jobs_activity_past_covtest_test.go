package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestValidateActivityRootRef_BadRef covers the decodeRef error path.
func TestValidateActivityRootRef_BadRef(t *testing.T) {
	t.Parallel()
	err := validateActivityRootRef(":::", "sess")
	if err == nil {
		t.Fatal("expected error for bad ref")
	}
}

// TestValidateActivityRootRef_ProjectBoundary covers the projectID != "" path.
func TestValidateActivityRootRef_ProjectBoundary(t *testing.T) {
	t.Parallel()
	ref := "proj:projX:sess"
	err := validateActivityRootRef(ref, "sess")
	if err == nil {
		t.Fatal("expected error for project boundary crossing")
	}
}

// TestValidateActivityRootRef_SessionMismatch covers the sessionID mismatch
// path.
func TestValidateActivityRootRef_SessionMismatch(t *testing.T) {
	t.Parallel()
	ref := bucketref.RefFor("", "other")
	err := validateActivityRootRef(ref, "sess")
	if err == nil {
		t.Fatal("expected error for session mismatch")
	}
}

// TestValidateActivityRootRef_OK covers the happy path.
func TestValidateActivityRootRef_OK(t *testing.T) {
	t.Parallel()
	ref := bucketref.RefFor("", "sess")
	if err := validateActivityRootRef(ref, "sess"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestValidateActivityRootRef_Empty covers the empty-ref early return.
func TestValidateActivityRootRef_Empty(t *testing.T) {
	t.Parallel()
	if err := validateActivityRootRef("", "sess"); err != nil {
		t.Fatalf("unexpected error for empty ref: %v", err)
	}
	if err := validateActivityRootRef("  ", "sess"); err != nil {
		t.Fatalf("unexpected error for whitespace ref: %v", err)
	}
}

// TestLoadSessionJobActivityTree_BadRef covers the top-level ref validation
// error.
func TestLoadSessionJobActivityTree_BadRef(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	_, err := LoadSessionJobActivityTree(context.Background(), stateDir, "sess", appwire.JobsListParams{Ref: ":::"})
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
	_, err := loadHistoricalActivityBase(stateDir, sessionID, true, newHistoricalActivityCache(context.Background(), ""))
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
	jobsPath := filepath.Join(jobsDir(stateDir, sessionID), "jobs.jsonl")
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
	_, err := loadHistoricalActivityBase(stateDir, sessionID, false, newHistoricalActivityCache(context.Background(), ""))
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
	jobsPath := filepath.Join(jobsDir(stateDir, sessionID), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(jobsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Write malformed content that will fail ReadEvents.
	if err := os.WriteFile(jobsPath, []byte("not valid jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadHistoricalActivityBase(stateDir, sessionID, false, newHistoricalActivityCache(context.Background(), ""))
	if err == nil {
		t.Fatal("expected error for malformed jobs.jsonl")
	}
}

// TestLoadHistoricalActivityBase_StableActivityReadError covers the
// delegatestore.ReadEventsWithDiagnostics error in loadHistoricalStableActivity
// by writing a malformed delegates.jsonl.
func TestLoadHistoricalActivityBase_StableActivityReadError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "stablereaderr"
	savePastActivityMeta(t, stateDir, sessionID, "StableReadErr")
	writeOneHistoricalJob(t, stateDir, sessionID)
	// Write a malformed delegates.jsonl at the root session's jobs dir.
	dlgPath := filepath.Join(jobsDir(stateDir, sessionID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlgPath, []byte("not valid jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadHistoricalActivityBase(stateDir, sessionID, false, newHistoricalActivityCache(context.Background(), ""))
	if err == nil {
		t.Fatal("expected error for malformed delegates.jsonl")
	}
}

// TestLoadHistoricalActivityBase_StableActivityFoldError covers the
// delegatestore.Fold error in loadHistoricalStableActivity
// by writing a delegates.jsonl with an orphan event that fails folding.
func TestLoadHistoricalActivityBase_StableActivityFoldError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := "stablefolderr"
	savePastActivityMeta(t, stateDir, sessionID, "StableFoldErr")
	writeOneHistoricalJob(t, stateDir, sessionID)
	// Write a delegates.jsonl with a valid version header but an orphan
	// finished event that will fail Fold.
	dlgPath := filepath.Join(jobsDir(stateDir, sessionID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Write a valid header + a batch with an orphan event.
	raw := []byte("{\"version\":1}\n{\"events\":[{\"kind\":\"delegate_run_finished\",\"delegate_id\":\"dlg_orphan\",\"run_finished\":{\"generation\":1,\"outcome\":{\"status\":\"completed\"}}}]\n")
	if err := os.WriteFile(dlgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadHistoricalActivityBase(stateDir, sessionID, false, newHistoricalActivityCache(context.Background(), ""))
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
	dlgPath := filepath.Join(jobsDir(stateDir, rootID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlgPath, []byte("not valid jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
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
	dlgPath := filepath.Join(jobsDir(stateDir, rootID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(dlgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\"version\":1}\n{\"events\":[{\"kind\":\"delegate_run_finished\",\"delegate_id\":\"dlg_orphan\",\"run_finished\":{\"generation\":1,\"outcome\":{\"status\":\"completed\"}}}]\n")
	if err := os.WriteFile(dlgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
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
	rows, _, err := loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The delegate is owned by otherID, not rootID, so it should be skipped.
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows, got %d: %+v", len(rows), rows)
	}
}

// TestLoadHistoricalStableActivityWithAttention_UsesBoundedScan asserts
// loadHistoricalStableActivityWithAttention -- reachable from the hub's
// ThreadRead RPC via LoadSessionDelegateStatus -- reads delegates.jsonl
// through scanDelegateJournal (delegatestore.ScanEventsFrom, ctx-aware
// and, via historicalDelegateFoldCache, incremental), never the raw,
// context-blind ReadEventsWithDiagnostics, and reads it exactly once per
// call.
func TestLoadHistoricalStableActivityWithAttention_UsesBoundedScan(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "attnbounded"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "childattnbounded", "task"))

	var calls int32
	original := scanDelegateJournal
	scanDelegateJournal = func(ctx context.Context, path string, fromOffset int64, limits delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		atomic.AddInt32(&calls, 1)
		return original(ctx, path, fromOffset, limits)
	}
	defer func() { scanDelegateJournal = original }()

	rows, _, err := loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if calls != 1 {
		t.Fatalf("scanDelegateJournal called %d times, want 1", calls)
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

	_, _, err := loadHistoricalStableActivityWithAttention(ctx, stateDir, rootID, rootID)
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

	_, _, err := loadHistoricalStableActivityWithAttention(ctx, stateDir, rootID, rootID)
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
	dlgPath := filepath.Join(jobsDir(stateDir, rootID), "delegates.jsonl")
	f, err := os.OpenFile(dlgPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"events":[{"kind`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	_, diags, err := loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Contains(diags, "delegate_journal_torn_tail: ignored unterminated trailing batch") {
		t.Fatalf("expected torn tail diagnostic, got %v", diags)
	}
}

// TestActivityRootIDFromMeta covers both branches.
func TestActivityRootIDFromMeta(t *testing.T) {
	t.Parallel()
	// With root ID in meta.
	meta := schema.SessionMeta{JobTreeRootSessionID: "root123"}
	if got := activityRootIDFromMeta("sess", meta); got != "root123" {
		t.Fatalf("got %q, want root123", got)
	}
	// Without root ID in meta — falls back to sessionID.
	meta = schema.SessionMeta{}
	if got := activityRootIDFromMeta("sess", meta); got != "sess" {
		t.Fatalf("got %q, want sess", got)
	}
	// With whitespace-only root ID — falls back to sessionID.
	meta = schema.SessionMeta{JobTreeRootSessionID: "  "}
	if got := activityRootIDFromMeta("sess", meta); got != "sess" {
		t.Fatalf("got %q, want sess", got)
	}
}

// TestActivityRevisionFromMeta covers the revision extraction.
func TestActivityRevisionFromMeta(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{JobTreeRevision: 42}
	if got := activityRevisionFromMeta(meta); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}

// TestActivityLabelFromMeta covers both branches.
func TestActivityLabelFromMeta(t *testing.T) {
	t.Parallel()
	// No error — uses activitySessionLabel (which returns the session Name).
	meta := schema.SessionMeta{ID: "sess", Name: "My Session"}
	if got := activityLabelFromMeta("sess", meta, nil); got != "My Session" {
		t.Fatalf("activityLabelFromMeta (no err) = %q, want %q", got, "My Session")
	}
	// With error — falls back to sessionID.
	if got := activityLabelFromMeta("mysession", schema.SessionMeta{}, os.ErrNotExist); got != "mysession" {
		t.Fatalf("got %q, want mysession", got)
	}
}

// TestHistoricalActivityUsage_NoTranscript covers the error return when the
// transcript file doesn't exist.
func TestHistoricalActivityUsage_NoTranscript(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	got := historicalActivityUsage(stateDir, "noexist", schema.SessionMeta{})
	if got != nil {
		t.Fatalf("expected nil for missing transcript, got %+v", got)
	}
}

// TestLoadSessionJobActivityTree_ContinuationError covers the continuation
// path error when buildActivityFullSnapshot fails.
func TestLoadSessionJobActivityTree_ContinuationError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "continuerr"
	// Set up minimal state so the initial snapshot loads but the continuation
	// build fails. We need a valid root with meta but no jobs file.
	savePastActivityMeta(t, stateDir, rootID, "Root")
	// Call with a continuation param — buildActivityFullSnapshot will try to
	// load the root's jobs and fail because there's no delegates.jsonl.
	_, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: "some/continuation"})
	if err == nil {
		t.Fatalf("LoadSessionJobActivityTree with continuation: expected error, got nil")
	}
}

// A session with neither jobs nor delegates still reports the tree revision its
// own metadata records.
func TestLoadSessionJobActivityTree_EmptySessionReportsItsRevision(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "emptyrootrev"
	savePastActivityMetaWithTreeRevision(t, stateDir, rootID, "EmptyRoot", "", 7)
	tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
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
	dlgPath := filepath.Join(jobsDir(stateDir, rootID), "delegates.jsonl")
	f, err := os.OpenFile(dlgPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"events":[{"kind`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	_, _, diags, err := loadHistoricalStableActivity(newHistoricalActivityCache(context.Background(), ""), stateDir, rootID, rootID)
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
	rows, _, _, err := loadHistoricalStableActivity(newHistoricalActivityCache(context.Background(), ""), stateDir, rootID, rootID)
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
	dlgPath := filepath.Join(jobsDir(stateDir, rootID), "delegates.jsonl")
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

	_, _, err = loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
	// Following the ref would look for a transcript that does not exist.
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want the ref into another project refused", err)
	}
}

package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestTrimActivityTreeToFit(t *testing.T) {
	t.Parallel()
	// A small tree fits within activityMaxEncodedBytes and is returned as-is.
	tree := appwire.JobActivityTree{
		Revision: 1,
		Root: appwire.JobActivitySession{
			SessionID: "root", Ref: "local:root",
			Entries: []appwire.JobActivityEntry{{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "j1"})}},
		},
	}
	got, err := trimActivityTreeToFit(tree, "root", nil, 0, activityTrimResume{})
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
	// Build a tree whose encoded size exceeds activityMaxEncodedBytes (4MB).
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
	got, err := trimActivityTreeToFit(tree, "root", nil, 0, activityTrimResume{})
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
	shape.Root.Branch.Continuation = encodeActivityContinuation(activityContinuation{
		Version: activityContinuationVersion, RootID: "root", SessionID: "root",
	})
	recomputeActivitySession(&shape.Root)
	entryless, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	label := strings.Repeat("p", activityMaxEncodedBytes-len(entryless)-slack)
	return appwire.JobActivityTree{Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root", Label: label,
		Entries: []appwire.JobActivityEntry{{Kind: "shell", Job: new(appwire.JobActivityJob{
			JobID: "job_huge", Description: strings.Repeat("h", activityMaxEncodedBytes),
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

	got, err := trimActivityTreeToFit(tree, "root", nil, 0, activityTrimResume{})
	if err != nil {
		t.Fatal(err)
	}
	cont, err := decodeActivityContinuation(got.Root.Branch.Continuation, "root")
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
		t.Fatalf("server log %q does not name the entry, so a %d-byte response over the %d-byte limit goes unreported", logged.String(), len(raw), activityMaxEncodedBytes)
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
		Label:   strings.Repeat("p", activityMaxEncodedBytes+(16<<10)),
		Entries: []appwire.JobActivityEntry{},
	}}

	got, err := trimActivityTreeToFit(tree, "root", nil, 0, activityTrimResume{})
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

	got, err := trimActivityTreeToFit(tree, "root", nil, 0, activityTrimResume{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > activityMaxEncodedBytes {
		t.Fatalf("trimmed response is %d bytes, %d over the %d-byte limit -- a skip has to be measured with the diagnostic it writes", len(raw), len(raw)-activityMaxEncodedBytes, activityMaxEncodedBytes)
	}
	// Having no room for the explanation is not a reason to hand back a token
	// that produces this same page forever.
	cont, err := decodeActivityContinuation(got.Root.Branch.Continuation, "root")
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
	if _, ok := trimActivityTrailingEntry(session, "root", nil, nil, 0, activityTrimResume{}); ok {
		t.Error("empty entries should return false")
	}
	if _, ok := trimActivityTrailingEntry(nil, "root", nil, nil, 0, activityTrimResume{}); ok {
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
	if _, ok := trimActivityTrailingEntry(session, "root", nil, nil, 0, activityTrimResume{}); !ok {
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
// trimActivityTrailingEntry mints a continuation carrying the trimmed
// session's own JobsEpoch/DelegatesEpoch from the projection snapshot,
// rather than the zero value: omitting them would weaken the staleness
// check a resumed continuation relies on. The per-session epochs map
// lets a nested session (whose own JobsEpoch differs from its
// ancestors') get ITS OWN epoch embedded, not an ancestor's.
func TestTrimActivityTrailingEntry_EmbedsEpochsInContinuation(t *testing.T) {
	t.Parallel()
	session, child := activitySessionWithChildJobs("j1")
	epochs := map[string]activitySessionEpochs{
		"root":  {jobs: 7, delegates: 9},
		"child": {jobs: 42, delegates: 9},
	}
	if _, ok := trimActivityTrailingEntry(session, "root", nil, epochs, 17, activityTrimResume{}); !ok {
		t.Fatal("expected trailing entry to be trimmed")
	}
	if child.Branch.Continuation == "" {
		t.Fatal("expected a continuation token on the trimmed child")
	}
	cont, err := decodeActivityContinuation(child.Branch.Continuation, "root")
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
// markActivitySessionTruncated mints a continuation carrying the root's
// live-clock Revision (budget.revision) -- the value a live resume's
// staleness check compares against to detect a mutation between mint and
// resume. Its JobsEpoch/DelegatesEpoch threading is exercised elsewhere.
func TestMarkActivitySessionTruncated_EmbedsRevisionInContinuation(t *testing.T) {
	t.Parallel()
	session := &appwire.JobActivitySession{SessionID: "root"}
	budget := newBoundedActivityBudget("root", time.Unix(1, 0).UTC(), 17)
	markActivitySessionTruncated(session, budget, "root", nil, 3, activitySessionEpochs{jobs: 42, delegates: 9})
	if session.Branch.Continuation == "" {
		t.Fatal("expected a continuation token")
	}
	cont, err := decodeActivityContinuation(session.Branch.Continuation, "root")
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
	resume := activityTrimResume{depth: 1, index: 5}
	if _, ok := trimActivityTrailingEntry(session, "root", nil, nil, 0, resume); !ok {
		t.Fatal("expected the child's trailing entry to be trimmed")
	}
	cont, err := decodeActivityContinuation(child.Branch.Continuation, "root")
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
	lastChildEntry, ok := trimActivityTrailingEntry(session, "root", nil, nil, 0, resume)
	if !ok {
		t.Fatal("expected the child's remaining entry to be trimmed")
	}
	if !lastChildEntry.unrepresentable {
		t.Fatal("the child is the page's target and kept nothing back, so its drop must be offered for a skip")
	}
	// The production skip: advance to the entry's own position + 1, then name
	// it if the page can carry the sentence — which this tiny tree can.
	mintActivityTrimContinuation(lastChildEntry, "root", lastChildEntry.index+1, nil, 0)
	skipTree := appwire.JobActivityTree{Root: *session}
	if err := explainActivitySkippedEntry(&skipTree, lastChildEntry); err != nil {
		t.Fatalf("explain the skipped entry: %v", err)
	}
	skipped, err := decodeActivityContinuation(child.Branch.Continuation, "root")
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
	rootEntry, ok := trimActivityTrailingEntry(session, "root", nil, nil, 0, resume)
	if !ok {
		t.Fatal("expected the root's delegate entry to be trimmed")
	}
	if rootEntry.unrepresentable {
		t.Fatal("the root is not the page's target, so an entry alone there is not thereby unrenderable")
	}
	rootCont, err := decodeActivityContinuation(session.Branch.Continuation, "root")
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

// TestCollectActivitySessionEpochs covers the helper trimActivityTrailingEntry
// relies on to look up a session's own generations after projection has
// already flattened the internal snapshot tree to its wire shape (which
// carries none of its own): each session in the tree, nested arbitrarily
// deep, must map to ITS OWN pair, not an ancestor's. A live root sits above
// closed children with real generations, which is exactly when taking the
// root's would mint zeros for a token the resume checks against the child's.
func TestCollectActivitySessionEpochs(t *testing.T) {
	t.Parallel()
	grandchild := &activitySessionSnapshot{SessionID: "grandchild", JobsEpoch: 100, DelegatesEpoch: 3}
	child := &activitySessionSnapshot{
		SessionID: "child", JobsEpoch: 42, DelegatesEpoch: 9,
		Children: map[string]*activitySessionSnapshot{"grandchild": grandchild},
	}
	root := activitySessionSnapshot{
		SessionID: "root", JobsEpoch: 7,
		Children: map[string]*activitySessionSnapshot{"child": child},
	}
	got := collectActivitySessionEpochs(root)
	want := map[string]activitySessionEpochs{
		"root":       {jobs: 7},
		"child":      {jobs: 42, delegates: 9},
		"grandchild": {jobs: 100, delegates: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("collectActivitySessionEpochs = %+v, want %+v", got, want)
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
	epochs := map[string]activitySessionEpochs{
		"root":  {},
		"child": {jobs: 42, delegates: 9},
	}
	if _, ok := trimActivityTrailingEntry(session, "root", nil, epochs, 0, activityTrimResume{}); !ok {
		t.Fatal("expected the child's trailing entry to be trimmed")
	}
	cont, err := decodeActivityContinuation(child.Branch.Continuation, "root")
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
	cont := activityContinuation{Version: activityContinuationVersion, RootID: "root", SessionID: "root", Path: []string{"dlg_1"}}
	encoded := encodeActivityContinuation(cont)
	if encoded == "" {
		t.Fatal("encoded continuation is empty")
	}
	decoded, err := decodeActivityContinuation(encoded, "root")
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
	if _, err := decodeActivityContinuation("", "root"); err == nil {
		t.Fatal("empty token should error")
	}
	// Whitespace-only token.
	if _, err := decodeActivityContinuation("   ", "root"); err == nil {
		t.Fatal("whitespace token should error")
	}
	// Missing root or session.
	bad := encodeActivityContinuation(activityContinuation{Version: activityContinuationVersion, RootID: "", SessionID: ""})
	if _, err := decodeActivityContinuation(bad, ""); err == nil {
		t.Fatal("missing root/session should error")
	}
	// Invalid root token.
	badRoot := encodeActivityContinuation(activityContinuation{Version: activityContinuationVersion, RootID: "bad root!", SessionID: "root"})
	if _, err := decodeActivityContinuation(badRoot, ""); err == nil {
		t.Fatal("invalid root token should error")
	}
	// Invalid session token.
	badSession := encodeActivityContinuation(activityContinuation{Version: activityContinuationVersion, RootID: "root", SessionID: "bad session!"})
	if _, err := decodeActivityContinuation(badSession, ""); err == nil {
		t.Fatal("invalid session token should error")
	}
	// Invalid path hop.
	badHop := encodeActivityContinuation(activityContinuation{Version: activityContinuationVersion, RootID: "root", SessionID: "root", Path: []string{"bad hop!"}})
	if _, err := decodeActivityContinuation(badHop, "root"); err == nil {
		t.Fatal("invalid path hop should error")
	}
}

func TestDecodeActivityContinuation_Validation(t *testing.T) {
	t.Parallel()
	valid := encodeActivityContinuation(activityContinuation{Version: activityContinuationVersion, RootID: "root", SessionID: "root", Path: []string{"dlg_1"}})
	if got, err := decodeActivityContinuation(valid, "root"); err != nil || got.SessionID != "root" || !reflect.DeepEqual(got.Path, []string{"dlg_1"}) {
		t.Fatalf("decode valid=(%+v,%v)", got, err)
	}
	for _, token := range []string{
		strings.Repeat("a", 16*1024+1),
		"%%%",
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":99,"root":"root","session":"root"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":3,"root":"root","session":"root","path":["dlg_1","dlg_1"]}`)),
	} {
		if _, err := decodeActivityContinuation(token, "root"); err == nil {
			t.Fatalf("invalid continuation accepted: %q", token)
		}
	}
}

// TestJobActivityTree_LiveContinuationRejectedAfterRevisionChanges asserts
// a live root's continuation is rejected on resume once the tree has
// mutated since mint time: a live root's JobsEpoch/DelegatesEpoch are
// always 0 (loadLiveActivityBase reads neither fold cache), so the epoch
// check in loadActivitySnapshotForParams provides no protection
// at all for a live continuation -- 0 == 0 always passes, even across a
// real mutation. This mints a valid live continuation (Path nil, matching
// markActivitySessionTruncated's own shape for the root's own list),
// forces a real mutation on the live tree (bumping jobActivityClock the
// same way an actual job-started/job-finished event would), and asserts
// resuming with the now-stale continuation is rejected -- proving the
// Revision check in loadActivitySnapshotForParams actually
// fires, not just that continuations carry the field.
func TestJobActivityTree_LiveContinuationRejectedAfterRevisionChanges(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)
	if s.jobActivityClock == nil {
		t.Fatal("expected a top-level live session to have a jobActivityClock")
	}
	cont := activityContinuation{
		Version:   activityContinuationVersion,
		RootID:    s.ID(),
		SessionID: s.ID(),
		Revision:  s.jobActivityClock.Revision(),
	}
	token := encodeActivityContinuation(cont)
	if token == "" {
		t.Fatal("expected a non-empty encoded continuation")
	}

	// A real mutation on the live tree (the shape a job-started/finished
	// event actually produces) bumps the clock's revision, making the
	// continuation minted above stale.
	s.jobActivityClock.NextRevision()

	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token}); err == nil {
		t.Fatal("expected the stale live continuation to be rejected")
	} else if !strings.Contains(err.Error(), "live session changed") {
		t.Fatalf("error = %v, want a live-session-changed staleness error", err)
	}

	// Sanity check the positive case: a continuation minted against the
	// CURRENT revision is accepted.
	fresh := activityContinuation{
		Version:   activityContinuationVersion,
		RootID:    s.ID(),
		SessionID: s.ID(),
		Revision:  s.jobActivityClock.Revision(),
	}
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: encodeActivityContinuation(fresh)}); err != nil {
		t.Fatalf("continuation minted against the current revision was rejected: %v", err)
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

// TestJobActivityTree_LiveRootChildContinuationSurvivesHistoricalEpochs pins
// that a live root can page into a closed child. A live root reads neither
// fold cache, so every generation it mints is zero; the child it points at is
// read historically and reports the real generation of the journals it
// folded. Comparing the two rejects a continuation minted seconds earlier
// against journals nobody touched, and the branch becomes unreachable.
func TestJobActivityTree_LiveRootChildContinuationSurvivesHistoricalEpochs(t *testing.T) {
	t.Parallel()
	stateDir := realTempDirForTest(t)
	const delegateID = "dlg_live_epoch"
	const childID = "childliveepoch"
	s, _ := seedWarmLiveChildActivity(t, stateDir, delegateID, childID, time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC())
	// Restamp the delegate journal so the child's next historical read
	// reports a nonzero generation.
	bumpFoldGeneration(t, filepath.Join(jobmgr.JobsDir(stateDir, s.ID()), "delegates.jsonl"), func() {
		if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{}); err != nil {
			t.Fatalf("observe the delegate journal gone: %v", err)
		}
	})
	childBase, err := loadHistoricalActivityBase(stateDir, childID, true, newHistoricalActivityCache(context.Background(), s.ID()))
	if err != nil {
		t.Fatalf("load the child historically: %v", err)
	}
	if childBase.snapshot.DelegatesEpoch == 0 {
		t.Fatal("fixture did not move the delegate journal's generation; the mismatch under test cannot occur")
	}

	// What a page under this live root mints for the child: the child's own
	// generations — the session the token targets is the one whose journals
	// a resume folds — and the live revision.
	token := liveChildContinuationToken(s, delegateID, childID, childBase)
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token}); err != nil {
		t.Fatalf("live root's own continuation into its untouched closed child was rejected: %v", err)
	}
}

// TestJobActivityTree_LiveRootChildContinuationRejectedAfterTheChildIsRewritten
// is the other half: a closed child's journal rewritten between mint and
// resume has to be caught. The live root's revision cannot see it — that clock
// moves for what the daemon does under this root, not for a file rewritten
// out of band — so the generations the token carries are the only evidence,
// and they are the target's own.
func TestJobActivityTree_LiveRootChildContinuationRejectedAfterTheChildIsRewritten(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const delegateID = "dlg_rewritten_child"
	const childID = "childrewritten"
	s, childJobsPath := seedWarmLiveChildActivity(t, stateDir, delegateID, childID, time.Unix(40, 0).UTC(), time.Unix(50, 0).UTC())
	childBase, err := loadHistoricalActivityBase(stateDir, childID, true, newHistoricalActivityCache(context.Background(), s.ID()))
	if err != nil {
		t.Fatalf("load the child historically: %v", err)
	}
	token := liveChildContinuationToken(s, delegateID, childID, childBase)

	// The child's journal is replaced — the case a ResumeIndex is unsafe to
	// apply across, and the one the root's clock never sees.
	bumpFoldGeneration(t, childJobsPath, func() {
		// Straight at the fold cache: a session load stats a jobs journal and
		// skips it when it is missing, so only this read observes the absence
		// that moves the generation.
		if _, _, _, err := historicalJobFoldCache.Load(context.Background(), childJobsPath, scanJobJournal); err != nil {
			t.Fatalf("observe the child journal gone: %v", err)
		}
	})

	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token}); err == nil {
		t.Fatal("resumed into a closed child whose journal was rewritten; want the continuation refused")
	} else if !strings.Contains(err.Error(), "underlying journal changed") {
		t.Fatalf("error = %v, want a journal-changed staleness error", err)
	}
}

func seedWarmLiveChildActivity(t *testing.T, stateDir, delegateID, childID string, started, childStarted time.Time) (*Session, string) {
	t.Helper()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	descriptor := stableReadonlyDescriptor(s, delegateID)
	descriptor.ChildSessionID = childID
	descriptor.TranscriptRef = bucketref.RefFor("", childID)
	seedFinishedActivityDelegate(t, s, delegateID, descriptor, started)

	// The child has exited: its activity loads through the fold caches the
	// live root never touches.
	childJobsPath := s1cov_writeJobLog(t, stateDir, childID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: childStarted, JobID: "job_child",
		Type: jobstore.JobShell, OwnerSessionID: childID, VisibleToSession: childID,
		StartedAt: &childStarted, Description: "child shell",
	})
	savePastActivityMetaWithTreeRevision(t, stateDir, childID, "Child", s.ID(), 0)

	// Warm the delegate fold cache so a later restamp moves the generation.
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{}); err != nil {
		t.Fatalf("warm the fold caches: %v", err)
	}
	return s, childJobsPath
}

func liveChildContinuationToken(s *Session, delegateID, childID string, childBase activityLoadedBase) string {
	return encodeActivityContinuation(activityContinuation{
		Version:        activityContinuationVersion,
		RootID:         s.ID(),
		SessionID:      childID,
		Path:           []string{delegateID},
		JobsEpoch:      childBase.snapshot.JobsEpoch,
		DelegatesEpoch: childBase.snapshot.DelegatesEpoch,
		Revision:       s.jobActivityClock.Revision(),
	})
}

func seedFinishedActivityDelegate(t *testing.T, s *Session, delegateID string, descriptor delegatestore.Descriptor, started time.Time) {
	t.Helper()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		result:                  "complete",
		communicated:            true,
		structuredResultPresent: true,
		descriptor:              descriptor,
		startedAt:               started,
		latestActivityAt:        started.Add(time.Second),
		endedAt:                 started.Add(2 * time.Second),
	})
	seedStableReadonlyFinish(t, s, delegateID, descriptor, started, finish, true)
}

// seedRetainedActivityDelegate seeds one finished, acknowledged delegate on a
// live session, the shape a completed delegate leaves behind in the activity
// tree.
func seedRetainedActivityDelegate(t *testing.T, s *Session, delegateID string) {
	t.Helper()
	descriptor := stableReadonlyDescriptor(s, delegateID)
	seedFinishedActivityDelegate(t, s, delegateID, descriptor, time.Unix(30, 0).UTC())
}

// TestJobActivityTree_LiveContinuationRejectedAfterADelegateAppears pins that
// a live root's revision means "the shape of this tree changed", not only
// "a shell job started or finished". A session's entries are its shell jobs
// followed by its delegates in sorted order, so a delegate created between
// pages inserts into that list and moves every entry after it: a ResumeIndex
// minted before it lands somewhere else entirely, redelivering one entry and
// stepping over another. The continuation has to be refused, the same as for
// any other mutation the live fence exists to catch.
func TestJobActivityTree_LiveContinuationRejectedAfterADelegateAppears(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	seedRetainedActivityDelegate(t, s, "dlg_b")
	page, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(page.Root.Entries) != 1 {
		t.Fatalf("first page entries = %d, want 1", len(page.Root.Entries))
	}
	token := encodeActivityContinuation(activityContinuation{
		Version:     activityContinuationVersion,
		RootID:      s.ID(),
		SessionID:   s.ID(),
		ResumeIndex: 1,
		Revision:    s.jobActivityClock.Revision(),
	})

	// A delegate created now sorts ahead of dlg_b and shifts it by one.
	seedRetainedActivityDelegate(t, s, "dlg_a")

	resumed, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token})
	if err == nil {
		delivered := make([]string, 0, len(resumed.Root.Entries))
		for _, entry := range resumed.Root.Entries {
			if entry.Delegate != nil {
				delivered = append(delivered, entry.Delegate.DelegateID)
			}
		}
		t.Fatalf("resume delivered %v against a list that shifted under it; want the continuation refused", delivered)
	}
	if !strings.Contains(err.Error(), "live session changed") {
		t.Fatalf("error = %v, want a live-session-changed staleness error", err)
	}
}

// TestJobTreeShapeChange_SurvivesARestart pins that the revision a delegate
// creation moves reaches the session's metadata. The live fence is only worth
// the durability of the number behind it: a restart restores the clock from
// the last saved revision, so a move that never reached disk lets a
// continuation minted against the old delegate list be accepted against the
// new one — the very reordering the fence exists to catch.
func TestJobTreeShapeChange_SurvivesARestart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)
	s.maybeAutoSave()
	before := s.jobActivityClock.Revision()

	// What appending a delegate_created event does, and what the commit that
	// appended it does once it is off the delegate tree's lock.
	s.noteJobTreeShapeChange()
	moved := s.jobActivityClock.Revision()
	if moved <= before {
		t.Fatalf("revision = %d, want it past %d", moved, before)
	}
	s.persistJobTreeShapeChange()

	meta, err := schema.LoadSessionMeta(stateDir, s.ID())
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	if meta.JobTreeRevision < moved {
		t.Fatalf("persisted JobTreeRevision = %d, want at least %d -- a restart would restore a revision from before the delegate appeared and accept a continuation minted against the old list", meta.JobTreeRevision, moved)
	}

	// A restore reads that number back, so the continuation minted before the
	// delegate appeared stays refused.
	restored := supervision.NewJobActivityClock(s.ID())
	restored.EnsureAtLeast(meta.JobTreeRevision)
	if restored.Revision() < moved {
		t.Fatalf("restored revision = %d, want at least %d", restored.Revision(), moved)
	}
}

// TestMarkActivitySessionTruncated_ReportsTheSessionWhenThePathCannotBeNamed
// covers the mid-list cutoff's half of the path bound. It builds its path the
// same absolute way the size trim does, from the tree's root down, so a page
// resumed several hops deep can reach a length decodeActivityContinuation
// refuses. A token nobody can submit is worse than none: the reader gets the
// session to request instead.
func TestMarkActivitySessionTruncated_ReportsTheSessionWhenThePathCannotBeNamed(t *testing.T) {
	t.Parallel()
	budget := newBoundedActivityBudget("root", time.Unix(10, 0).UTC(), 7)
	longest := make([]string, activityMaxContinuationPathLength)
	for i := range longest {
		longest[i] = fmt.Sprintf("dlg_%d", i)
	}

	atLimit := appwire.JobActivitySession{SessionID: "deep"}
	markActivitySessionTruncated(&atLimit, budget, "deep", longest, 3, activitySessionEpochs{})
	if !atLimit.Branch.Truncated || atLimit.Branch.Continuation == "" {
		t.Fatalf("a path exactly at the limit must still mint: truncated=%t continuation=%q", atLimit.Branch.Truncated, atLimit.Branch.Continuation)
	}
	if _, err := decodeActivityContinuation(atLimit.Branch.Continuation, "root"); err != nil {
		t.Fatalf("the token minted at the limit does not decode: %v", err)
	}
	if len(atLimit.Diagnostics) != 0 {
		t.Fatalf("diagnostics %q on a session that minted a usable token, want none", atLimit.Diagnostics)
	}

	tooLong := appwire.JobActivitySession{SessionID: "deep"}
	markActivitySessionTruncated(&tooLong, budget, "deep", append(longest, "dlg_one_too_many"), 3, activitySessionEpochs{})
	if !tooLong.Branch.Truncated {
		t.Fatal("a session cut off mid-list is truncated whether or not it can name a path back to itself")
	}
	if tooLong.Branch.Continuation != "" {
		t.Fatalf("continuation %q minted for a path of %d hops, which this service's own decoder refuses above %d", tooLong.Branch.Continuation, len(longest)+1, activityMaxContinuationPathLength)
	}
	want := activityUnreachableByPathDiagnostic("deep")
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
	legacy := encodeActivityContinuation(activityContinuation{
		Version:     activityContinuationVersion - 1,
		RootID:      "root",
		SessionID:   "root",
		ResumeIndex: 3,
	})
	_, err := decodeActivityContinuation(legacy, "root")
	if err == nil {
		t.Fatalf("a version-%d token was accepted; its fields do not mean what this build reads them as", activityContinuationVersion-1)
	}
	if !strings.Contains(err.Error(), "activity continuation is stale") {
		t.Fatalf("error %q, want the stale-continuation rejection the client restarts on", err)
	}
	if !strings.Contains(err.Error(), "restart pagination without a continuation") {
		t.Fatalf("error %q, want it to say what to do next", err)
	}

	current := encodeActivityContinuation(activityContinuation{
		Version:     activityContinuationVersion,
		RootID:      "root",
		SessionID:   "root",
		ResumeIndex: 3,
	})
	if _, err := decodeActivityContinuation(current, "root"); err != nil {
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

	got, err := trimActivityTreeToFit(tree, "root", nil, 0, activityTrimResume{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > activityMaxEncodedBytes {
		t.Fatalf("trimmed page is %d bytes, over the %d-byte limit", len(raw), activityMaxEncodedBytes)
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
	if raceDetectorEnabled {
		t.Skip("the measure-every-drop reference is too slow under -race; covered by the plain run")
	}
	for seed := range uint64(12) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			tree, resume := oversizedActivityTreeFixture(seed)
			fast, err := trimActivityTreeToFit(tree, "root", nil, 7, resume)
			if err != nil {
				t.Fatal(err)
			}

			original := activityTrimSlack
			activityTrimSlack = func(*appwire.JobActivitySession) int { return math.MaxInt / 2 }
			defer func() { activityTrimSlack = original }()
			tree, resume = oversizedActivityTreeFixture(seed)
			measured, err := trimActivityTreeToFit(tree, "root", nil, 7, resume)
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
func oversizedActivityTreeFixture(seed uint64) (appwire.JobActivityTree, activityTrimResume) {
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
			return activityMaxEncodedBytes + rng.IntN(1_000)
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
	budget := activityMaxEncodedBytes + []int{8_000, 300_000, 2_000_000}[rng.IntN(3)]
	root := session("root", budget, 0)
	resume := activityTrimResume{}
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
		resume = activityTrimResume{depth: 1, index: rng.IntN(500)}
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
	resume := activityTrimResume{index: 995}

	type point struct{ size, slack, droppedSince int }
	var points []point
	for {
		recomputeActivitySession(&tree.Root)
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
		dropped, ok := trimActivityTrailingEntry(&tree.Root, "root", nil, nil, 7, resume)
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
		{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "job_huge", Description: strings.Repeat("h", activityMaxEncodedBytes+(1<<20))})},
	}}
	tree := appwire.JobActivityTree{Revision: 7, Root: appwire.JobActivitySession{
		SessionID: "root", Ref: "local:root",
		// The fixed part: the page sits 50KB under the limit with only the
		// root's own entry, 30KB over it with the (emptied) delegate too.
		Label: strings.Repeat("p", activityMaxEncodedBytes-100_000),
		Entries: []appwire.JobActivityEntry{
			{Kind: "shell", Job: new(appwire.JobActivityJob{JobID: "job_keep", Description: strings.Repeat("k", 50_000)})},
			{Kind: "delegate", Delegate: &appwire.JobActivityDelegate{
				DelegateID: "dlg_target", ChildSessionID: "target", ChildRef: "local:" + strings.Repeat("r", 80_000), Child: target,
			}},
		},
	}}

	got, err := trimActivityTreeToFit(tree, "root", nil, 7, activityTrimResume{depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, entry := range got.Root.Entries {
		kept = append(kept, activityEntryRef(entry))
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
		recomputeActivitySession(&tree.Root)
		return tree
	}
	base, err := json.Marshal(build(0))
	if err != nil {
		t.Fatal(err)
	}
	tree := build(activityMaxEncodedBytes + 1_000 - len(base))

	got, err := trimActivityTreeToFit(tree, "root", nil, 7, activityTrimResume{})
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
	jobsPath := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs.jsonl")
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
	jobsPath := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "delegates.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "delegates.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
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
	dlgPath := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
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
		tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: continuation})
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
	s1cov_writeJobLog(t, stateDir, rootID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root_a",
		Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
	})
	// Fold the journal while it is there, so its deletion is something the
	// cache has to record rather than a path it never knew.
	if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{}); err != nil {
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
		s1cov_writeJobLog(t, stateDir, rootID, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root_a",
			Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
		})
		if _, err := os.Stat(rootJobsPath); err != nil {
			t.Fatalf("stat %s: %v, want the journal present now", rootJobsPath, err)
		}
		if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
			t.Fatal("resumed a token minted before the job journal existed; its position counts delegates only, and jobs now render ahead of them")
		}
	})

	t.Run("job journal goes away after the mint", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := "vanishesroot"
		rootJobsPath, _ := seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
		started := time.Unix(900, 0).UTC()
		s1cov_writeJobLog(t, stateDir, rootID, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: "job_root_a",
			Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &started,
		})
		token := firstActivityContinuation(t, stateDir, rootID)

		if err := os.Remove(rootJobsPath); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
			t.Fatal("resumed a token whose job journal has been deleted; the entries its position counts are gone with it")
		}
	})

	t.Run("delegate journal goes away after the mint", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := "dlgvanishesroot"
		seedAbsentJournalActivityRoot(t, stateDir, rootID, 12)
		token := firstActivityContinuation(t, stateDir, rootID)

		if err := os.Remove(filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
			t.Fatal("resumed a token whose delegate journal has been deleted; every entry its position counts came from that journal")
		}
	})
}

// firstActivityContinuation returns the continuation the first, unpaged
// request for rootID mints, failing the test when there is none.
func firstActivityContinuation(t *testing.T, stateDir, rootID string) string {
	t.Helper()
	tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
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
	cont, err := decodeActivityContinuation(token, rootID)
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
	delegatesPath := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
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
	original := scanDelegateJournal
	scanDelegateJournal = func(context.Context, string, int64, delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		return nil, 0, delegatestore.ReadDiagnostics{}, fmt.Errorf("delegates.jsonl line 13: %w", delegatestore.ErrLineTooLong)
	}
	defer func() { scanDelegateJournal = original }()

	// The contained read still serves a page.
	degraded, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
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
	if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: token}); err == nil {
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
	const jobCount = activityMaxWorkUnits + 120
	events := make([]jobstore.Event, 0, jobCount)
	for i := range jobCount {
		ts := started.Add(time.Duration(i) * time.Second)
		events = append(events, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: ts, JobID: fmt.Sprintf("job_%04d", i),
			Type: jobstore.JobShell, OwnerSessionID: rootID, VisibleToSession: rootID, StartedAt: &ts,
		})
	}
	s1cov_writeJobLog(t, stateDir, rootID, events...)
	savePastActivityMeta(t, stateDir, rootID, "Root")
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "unreadablepagingchild", "task"))
	savePastActivityMetaWithTreeRevision(t, stateDir, "unreadablepagingchild", "Child", rootID, 0)

	// Unreadable before the first page is built, and still unreadable when
	// the next one asks: the state never changes across this walk.
	original := scanDelegateJournal
	scanDelegateJournal = func(context.Context, string, int64, delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		return nil, 0, delegatestore.ReadDiagnostics{}, fmt.Errorf("delegates.jsonl line 1: %w", delegatestore.ErrLineTooLong)
	}
	defer func() { scanDelegateJournal = original }()

	delivered := map[string]bool{}
	continuation := ""
	for page := 1; ; page++ {
		if page > 6 {
			t.Fatalf("walked %d pages without exhausting the tree; delivered %d of %d jobs", page, len(delivered), jobCount)
		}
		tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Continuation: continuation})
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

// The journal commits a delegate before its child has a transcript, so a
// process lost in between, or a full disk, leaves a created delegate with no
// transcript file, or with one that has no complete header line. The file of a
// child that ran can be lost later. That delegate owes only what the journal
// queues, and its siblings and the roster stay readable. A transcript that has a
// header and cannot be read is still an error: its attention is unknown, not
// absent.
func TestLoadSessionDelegateStatus_ChildWithoutTranscript(t *testing.T) {
	t.Parallel()
	const (
		rootID      = "attnabsentroot"
		absentID    = "childattnabsent"
		siblingID   = "childattnsibling"
		absentRow   = "dlg_attnabsent"
		siblingRow  = "dlg_attnsibling"
		attentionID = "delegate:owed"
	)
	seed := func(t *testing.T) string {
		t.Helper()
		stateDir := t.TempDir()
		writePastDelegates(t, stateDir, rootID,
			pastStableDescriptor(rootID, absentID, "never started"),
			pastStableDescriptor(rootID, siblingID, "sibling"))
		writer, err := transcript.OpenWriter(transcriptPath(stateDir, siblingID))
		if err != nil {
			t.Fatalf("open sibling transcript: %v", err)
		}
		turn := schema.NewTurn(schema.TurnSteering, llm.User("report"))
		turn.AttentionID = attentionID
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatalf("append sibling attention: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close sibling transcript: %v", err)
		}
		if err := os.Remove(transcriptPath(stateDir, absentID)); err != nil {
			t.Fatalf("remove child transcript: %v", err)
		}
		return stateDir
	}
	load := func(t *testing.T, stateDir string) map[string]bool {
		t.Helper()
		status, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID})
		if err != nil {
			t.Fatalf("load delegate status: %v", err)
		}
		attention := make(map[string]bool, len(status))
		for _, row := range status {
			attention[row.DelegateID] = row.NeedsAttention
		}
		return attention
	}

	for name, content := range map[string][]byte{
		"no transcript":                nil,
		"empty transcript":             {},
		"header cut short":             []byte(`{"kind":"header","format_vers`),
		"blank line, header cut short": []byte("\n" + `{"kind":"header"`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := seed(t)
			if content != nil {
				if err := os.WriteFile(transcriptPath(stateDir, absentID), content, 0o600); err != nil {
					t.Fatalf("write child transcript: %v", err)
				}
			}
			got := load(t, stateDir)
			want := map[string]bool{absentRow: false, siblingRow: true}
			if !maps.Equal(got, want) {
				t.Fatalf("needs attention by delegate = %v, want %v", got, want)
			}
		})
	}

	for name, ran := range map[string]func(t *testing.T, stateDir string){
		"transcript lost after a report": func(t *testing.T, stateDir string) {
			appendPastDelegateEvents(t, stateDir, rootID,
				delegateControllerRunStartedEvent(absentRow, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
				delegatestore.Event{
					Kind:       delegatestore.EventDelegateRunFinished,
					DelegateID: absentRow,
					RunFinished: &delegatestore.RunFinished{
						Generation:  1,
						Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: time.Unix(15, 0).UTC()},
						Disposition: delegatestore.DispositionReported,
						DeliveryID:  absentRow + "/delivery/1",
						Packet:      &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"done"`)},
					},
				})
		},
		"transcript lost after the child was saved": func(t *testing.T, stateDir string) {
			savePastActivityMeta(t, stateDir, absentID, "saved")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := seed(t)
			ran(t, stateDir)
			got := load(t, stateDir)
			want := map[string]bool{absentRow: false, siblingRow: true}
			if !maps.Equal(got, want) {
				t.Fatalf("needs attention by delegate = %v, want %v", got, want)
			}
			status, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID})
			if err != nil {
				t.Fatalf("load delegate status: %v", err)
			}
			for _, row := range status {
				if lost := row.DelegateID == absentRow; lost != (len(row.Diagnostics) > 0) {
					t.Errorf("diagnostics of %s = %q, want some for the lost transcript alone", row.DelegateID, row.Diagnostics)
				}
			}
		})
	}

	t.Run("damaged header before records", func(t *testing.T) {
		t.Parallel()
		stateDir := seed(t)
		records, err := os.ReadFile(transcriptPath(stateDir, siblingID))
		if err != nil {
			t.Fatalf("read sibling transcript: %v", err)
		}
		_, entries, _ := strings.Cut(string(records), "\n")
		if entries == "" {
			t.Fatal("the sibling transcript holds no record behind its header")
		}
		damaged := `{"kind":"header","format_vers` + "\n" + entries
		if err := os.WriteFile(transcriptPath(stateDir, absentID), []byte(damaged), 0o600); err != nil {
			t.Fatalf("damage child transcript: %v", err)
		}
		if _, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID}); err == nil {
			t.Fatal("a damaged transcript that holds records read as no attention owed")
		}
	})

	t.Run("journal still queues attention", func(t *testing.T) {
		t.Parallel()
		stateDir := seed(t)
		appendPastDelegateEvents(t, stateDir, rootID, attentionQueuedEvent(absentRow, attentionID, true))
		if got := load(t, stateDir); !got[absentRow] {
			t.Fatalf("needs attention by delegate = %v, want the queued row raised", got)
		}
	})

	t.Run("unreadable transcript", func(t *testing.T) {
		t.Parallel()
		stateDir := seed(t)
		if err := os.Mkdir(transcriptPath(stateDir, absentID), 0o755); err != nil {
			t.Fatalf("block child transcript: %v", err)
		}
		if _, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID}); err == nil {
			t.Fatal("an unreadable transcript read as no attention owed")
		}
	})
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
	run := func(t *testing.T, attentionID string, journal []delegatestore.Event) map[string]delegateSnapshot {
		t.Helper()
		stateDir := t.TempDir()
		writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, childID, "task"))
		appendDelegateAttentionTurn(t, transcriptPath(stateDir, childID), childID, attentionID)
		appendPastDelegateEvents(t, stateDir, rootID, journal...)
		rows, _, err := loadHistoricalStableActivityWithAttention(context.Background(), stateDir, rootID, rootID)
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
		if row.needsAttention {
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
		if !row.needsAttention {
			t.Fatal("a genuinely unjournaled transcript row read as quiet")
		}
	})
}

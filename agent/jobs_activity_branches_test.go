package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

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

	childJobsPath := s1cov_writeJobLog(t, stateDir, childID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: childStarted, JobID: "job_child",
		Type: jobstore.JobShell, OwnerSessionID: childID, VisibleToSession: childID,
		StartedAt: &childStarted, Description: "child shell",
	})
	savePastActivityMetaWithTreeRevision(t, stateDir, childID, "Child", s.ID(), 0)

	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{}); err != nil {
		t.Fatalf("warm the fold caches: %v", err)
	}
	return s, childJobsPath
}

func liveChildContinuationToken(s *Session, delegateID, childID string, jobsEpoch, delegatesEpoch uint64) string {
	raw, err := json.Marshal(activityquery.Continuation{
		Version:        3,
		RootID:         s.ID(),
		SessionID:      childID,
		Path:           []string{delegateID},
		JobsEpoch:      jobsEpoch,
		DelegatesEpoch: delegatesEpoch,
		Revision:       s.jobActivityClock.Revision(),
	})
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func encodeAgentContinuation(cont activityquery.Continuation) string {
	raw, err := json.Marshal(cont)
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func appendPastDelegateEvents(t *testing.T, stateDir, rootSessionID string, events ...delegatestore.Event) {
	t.Helper()
	store, err := delegatestore.Open(filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl"))
	if err != nil {
		t.Fatalf("open delegate journal: %v", err)
	}
	defer func() { _ = store.Close() }()
	existing, err := store.Load()
	if err != nil {
		t.Fatalf("load delegate journal: %v", err)
	}
	state, err := delegatestore.Fold(existing)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		t.Fatalf("append delegate events: %v", err)
	}
}

func bumpFoldGeneration(t *testing.T, path string, observeAbsence func()) {
	t.Helper()
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
	observeAbsence()
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatalf("restore %s: %v", path, err)
	}
}

func decodeAgentContinuation(token, _ string) (activityquery.Continuation, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return activityquery.Continuation{}, err
	}
	var cont activityquery.Continuation
	return cont, json.Unmarshal(raw, &cont)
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

func seedRetainedActivityDelegate(t *testing.T, s *Session, delegateID string) {
	t.Helper()
	descriptor := stableReadonlyDescriptor(s, delegateID)
	seedFinishedActivityDelegate(t, s, delegateID, descriptor, time.Unix(30, 0).UTC())
}

func pastStableDescriptor(ownerSessionID, childSessionID, task string) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		ChildSessionID:   childSessionID,
		TranscriptRef:    bucketref.RefFor("", childSessionID),
		OwnerSessionID:   ownerSessionID,
		VisibleSessionID: ownerSessionID,
		Task:             task,
		AgentType:        "general",
		ToolNameCeiling:  []string{"communicate"},
		Resumable:        true,
	}
}

func writePastDelegates(t *testing.T, stateDir, rootSessionID string, descriptors ...delegatestore.Descriptor) {
	t.Helper()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, descriptor := range descriptors {
		writer, err := transcript.NewWriter(transcriptPath(stateDir, descriptor.ChildSessionID), transcript.Header{
			SessionID:       descriptor.ChildSessionID,
			ParentSessionID: descriptor.OwnerSessionID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	store, err := delegatestore.Open(filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make([]delegatestore.Event, 0, len(descriptors))
	for i, descriptor := range descriptors {
		events = append(events, delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			TS:         time.Unix(int64(i+1), 0).UTC(),
			DelegateID: "dlg_" + strings.TrimPrefix(descriptor.ChildSessionID, "child"),
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
		})
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func savePastActivityMeta(t *testing.T, stateDir, sessionID, name string) {
	t.Helper()
	savePastActivityMetaWithTreeRevision(t, stateDir, sessionID, name, "", 0)
}

func savePastActivityMetaWithTreeRevision(t *testing.T, stateDir, sessionID, name, rootID string, revision uint64) {
	t.Helper()
	meta := schema.SessionMeta{ID: sessionID, ProfileID: "openai", Model: "gpt-5.2", Name: name, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(), JobTreeRevision: revision}
	if strings.TrimSpace(rootID) != "" {
		meta.JobTreeRootSessionID = rootID
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta(%s): %v", sessionID, err)
	}
}

func pastFindDelegate(t *testing.T, root appwire.JobActivitySession, childID string) appwire.JobActivityDelegate {
	t.Helper()
	for _, entry := range root.Entries {
		if entry.Delegate != nil && entry.Delegate.ChildSessionID == childID {
			return *entry.Delegate
		}
	}
	t.Fatalf("no delegate child=%q in %+v", childID, root.Entries)
	return appwire.JobActivityDelegate{}
}

func writeRawSessionMeta(t *testing.T, path string, meta schema.SessionMeta) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir meta dir: %v", err)
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write meta: %v", err)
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

// TestDelegateStatusInfo_PayloadCapMatchesTheRead pins that the pushed
// delegate status drops the usage and worktree the activity read omits when the
// terminal packet's metadata runs past the payload cap. Without the same gate a
// pushed row carries fields a reconciliation read at the same revision removes,
// so the row flickers.
func TestDelegateStatusInfo_PayloadCapMatchesTheRead(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	metadata, err := json.Marshal(delegateTerminalPacketMetadata{
		Task:            strings.Repeat("t", activityquery.MaxDelegatePayloadBytes),
		CumulativeUsage: &schema.CumulativeUsage{InputTokens: 7, OutputTokens: 9, CacheReadTokens: 1, TotalTokens: 17},
		Worktree:        &delegateTerminalWorktreeReport{Path: "/tmp/wt", Branch: "b", HeadSHA: "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata) <= activityquery.MaxDelegatePayloadBytes {
		t.Fatalf("fixture metadata is %d bytes, want it over the %d-byte cap", len(metadata), activityquery.MaxDelegatePayloadBytes)
	}
	row := delegateSnapshot{
		id: "dlg_1",
		descriptor: delegatestore.Descriptor{
			ChildSessionID: "child", TranscriptRef: "local:child",
			OwnerSessionID: "root", Task: "brief",
		},
		lifecycle: delegateLifecycleRunning,
		phase:     delegatestore.PhaseRunning,
		latestPacket: &delegatestore.TerminalPacket{
			Kind: delegatestore.PacketReported, Metadata: metadata,
		},
	}
	info := delegateFrameStatusInfo(at, "root", row)
	if info.Usage != nil {
		t.Fatalf("pushed Usage = %+v, want it omitted over the %d-byte metadata cap", info.Usage, activityquery.MaxDelegatePayloadBytes)
	}
	if info.Worktree != nil {
		t.Fatalf("pushed Worktree = %+v, want it omitted over the %d-byte metadata cap", info.Worktree, activityquery.MaxDelegatePayloadBytes)
	}
	// A diagnostics status is not the frame, so it keeps them: the cap governs
	// push/read parity, not the detailed-status contract.
	diagnostics := delegateStatusInfoFromSnapshot(at, "root", row)
	if diagnostics.Usage == nil || diagnostics.Worktree == nil {
		t.Fatalf("diagnostics status dropped usage/worktree over the metadata cap")
	}
	snap := activityquery.SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]activityquery.DelegateRow{"dlg_1": delegateRowFromSnapshot(row)},
	}
	tree, err := activityquery.ProjectBoundedTree(snap, "root", 0, 0, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	delegate := tree.Root.Entries[0].Delegate
	if delegate.Usage != nil || delegate.Worktree != nil {
		t.Fatalf("read row carried usage/worktree the push omitted: %+v/%+v", delegate.Usage, delegate.Worktree)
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
	if _, ok := base.Snapshot.Delegates["dlg_middle"]; !ok {
		t.Fatalf("root roster = %v, want the delegate it created", maps.Keys(base.Snapshot.Delegates))
	}
	if _, ok := base.Snapshot.Delegates["dlg_leaf"]; ok {
		t.Fatalf("root roster = %v, want the nested delegate attributed to its creator, not the physical owner",
			maps.Keys(base.Snapshot.Delegates))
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

	snapshot, _, _, err := activityTreeCaches().LoadLiveActivitySnapshot(context.Background(), stateDir, rootID, s.jobActivityClock, liveActivityBaseLoader(s), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("LoadLiveActivitySnapshot: %v", err)
	}
	middleRow, ok := snapshot.Delegates[middleDelegateID]
	if !ok {
		t.Fatalf("live root roster = %v, want the row it created", maps.Keys(snapshot.Delegates))
	}
	childID := middleRow.Descriptor.ChildSessionID
	child := snapshot.Children[childID]
	if child == nil {
		t.Fatal("first historical child is absent: its nested delegates from the shared journal were hidden (#5643)")
	}
	if _, ok := child.Delegates[leafDelegateID]; !ok {
		t.Fatalf("degraded child delegates = %v, want the nested delegate row", maps.Keys(child.Delegates))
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

func delegateIDs(rows map[string]delegateSnapshot) []string {
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	return ids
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
	cont := activityquery.Continuation{
		Version:   3,
		RootID:    s.ID(),
		SessionID: s.ID(),
		Revision:  s.jobActivityClock.Revision(),
	}
	token := encodeAgentContinuation(cont)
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
	fresh := activityquery.Continuation{
		Version:   3,
		RootID:    s.ID(),
		SessionID: s.ID(),
		Revision:  s.jobActivityClock.Revision(),
	}
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: encodeAgentContinuation(fresh)}); err != nil {
		t.Fatalf("continuation minted against the current revision was rejected: %v", err)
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
	bumpFoldGeneration(t, filepath.Join(jobsDir(stateDir, s.ID()), "delegates.jsonl"), func() {
		if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{}); err != nil {
			t.Fatalf("observe the delegate journal gone: %v", err)
		}
	})
	_, delegatesState, _, err := activityTreeCaches().ScanRootDelegateState(context.Background(), stateDir, s.ID())
	if err != nil {
		t.Fatalf("ScanRootDelegateState: %v", err)
	}
	childJobsPath := filepath.Join(jobsDir(stateDir, childID), "jobs.jsonl")
	_, jobsEpoch, _, err := historicalJobFoldCache.Load(context.Background(), childJobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("load child jobs epoch: %v", err)
	}
	if delegatesState.Epoch == 0 {
		t.Fatal("fixture did not move the delegate journal's generation; the mismatch under test cannot occur")
	}

	// What a page under this live root mints for the child: the child's own
	// generations — the session the token targets is the one whose journals
	// a resume folds — and the live revision.
	token := liveChildContinuationToken(s, delegateID, childID, jobsEpoch, delegatesState.Epoch)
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
	_, delegatesState, _, err := activityTreeCaches().ScanRootDelegateState(context.Background(), stateDir, s.ID())
	if err != nil {
		t.Fatalf("ScanRootDelegateState: %v", err)
	}
	_, jobsEpoch, _, err := historicalJobFoldCache.Load(context.Background(), childJobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("load child jobs epoch: %v", err)
	}
	token := liveChildContinuationToken(s, delegateID, childID, jobsEpoch, delegatesState.Epoch)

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
	token := encodeAgentContinuation(activityquery.Continuation{
		Version:     3,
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

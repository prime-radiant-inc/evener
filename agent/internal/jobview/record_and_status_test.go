package jobview

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// openJobJournal opens a session's jobs.jsonl for a fixture, creating the
// directory the store lives in.
func openJobJournal(t *testing.T, dir string) *jobstore.Store {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create job dir: %v", err)
	}
	store, err := jobstore.OpenNoSync(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open job journal: %v", err)
	}
	return store
}

func appendJobEvent(t *testing.T, store *jobstore.Store, event jobstore.Event) {
	t.Helper()
	if err := store.Append(event); err != nil {
		t.Fatalf("append job event: %v", err)
	}
}

func closeJobJournal(t *testing.T, store *jobstore.Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("close job journal: %v", err)
	}
}

// writeJobJournalLines writes raw journal lines to dir/jobs.jsonl, for fixtures
// that must control the exact bytes (a torn append, a corrupt line).
func writeJobJournalLines(t *testing.T, dir string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create job dir: %v", err)
	}
	content := strings.Join(lines, "")
	if err := os.WriteFile(filepath.Join(dir, "jobs.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatalf("write job journal: %v", err)
	}
}

// writeSessionTombstone places the durable marker a removed session leaves
// beside its metadata, so a reader can tell that session was deleted.
func writeSessionTombstone(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	sessionsDir := filepath.Join(stateDir, schema.SessionsSubdir)
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatalf("create sessions dir: %v", err)
	}
	if err := schema.TombstoneSessionMeta(stateDir, sessionID, nil); err != nil {
		t.Fatalf("write session tombstone: %v", err)
	}
}

// jobStartedLine is the JSON a job's start lands in the journal as, so a raw
// fixture and a store-appended one describe the same event.
func jobStartedLine(jobID, ownerSession string, started time.Time) string {
	return `{"kind":"job_started","seq":1,"ts":"` + started.Format(time.RFC3339) +
		`","job_id":"` + jobID + `","type":"shell","owner_session_id":"` + ownerSession +
		`","visible_to_session_id":"` + ownerSession +
		`","started_at":"` + started.Format(time.RFC3339) + `"}`
}

// TestRetainedJobAuthorityKeysOnTheEncodedOwner pins the rule itself: authority
// is a fact about the journal a record was read from against the owner the job
// ID encodes, never a fact about what the row claims.
//
// The two records here are byte-identical in every field. The only difference is
// which journal each was read from, and that difference is the whole answer —
// which is why ranking on the row's own claim cannot express this rule.
func TestRetainedJobAuthorityKeysOnTheEncodedOwner(t *testing.T) {
	t.Parallel()
	ownerSession := identifier.MustNewSessionID()
	ancestorSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	rec := &jobstore.JobRecord{JobID: jobID, OwnerSessionID: ownerSession}

	if !retainedJobAuthority(jobID, ownerSession, rec) {
		t.Fatal("the owner journal's record is not authoritative")
	}
	if retainedJobAuthority(jobID, ancestorSession, rec) {
		t.Fatal("a forwarded copy read from an ancestor is authoritative; the field it carries is the owner's own, so only the journal can separate them")
	}
	if retainedJobAuthority(jobID, ownerSession, nil) {
		t.Fatal("a nil record is authoritative")
	}

	// A row whose claim the identifier contradicts is never authoritative, even
	// read from the encoded owner's own journal: the contradiction means the
	// record was folded from a start that described some other session's launch.
	contradictory := &jobstore.JobRecord{JobID: jobID, OwnerSessionID: ancestorSession}
	if retainedJobAuthority(jobID, ownerSession, contradictory) {
		t.Fatal("a record naming an owner the job ID contradicts is authoritative")
	}

	// An empty claim states nothing to contradict, and a job ID encoding no owner
	// leaves nothing to rank against.
	claimless := &jobstore.JobRecord{JobID: jobID}
	if !retainedJobAuthority(jobID, ownerSession, claimless) {
		t.Fatal("a pre-owner record read from the encoded owner's journal is not authoritative")
	}
	if retainedJobAuthority("job_x", ownerSession, claimless) {
		t.Fatal("a job ID encoding no owner gave its record authority")
	}
}

// TestLoadSessionJobRecordFallsBackToForwardedCopyWhenOwnerUnavailable pins the
// other half of the rule: when the owner's journal holds nothing, the forwarded
// copy is the answer rather than a not-found. Authoritative records are
// preferred, but they are not required — a dead descendant's only surviving row
// is the copy an ancestor forwarded, and dropping it would lose the job.
func TestLoadSessionJobRecordFallsBackToForwardedCopyWhenOwnerUnavailable(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

	// No journal at all for the owner: the descendant never ran, or its state is
	// gone. The ancestor's forwarded copy is the only surviving evidence.
	ancestorStore := openJobJournal(t, schema.SessionWorkDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	read, err := LoadSessionJobRecord(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobRecord: %v", err)
	}
	if !read.found || read.record == nil {
		t.Fatal("found = false, want the forwarded copy as fallback evidence")
	}
	if read.sourceSessionID != ancestorSession {
		t.Fatalf("sourceSessionID = %q, want %q: the copy came from this journal because the owner's held nothing",
			read.sourceSessionID, ancestorSession)
	}
	if read.record.OwnerSessionID != ownerSession {
		t.Fatalf("ownerSessionID = %q, want the owner %q the forwarded event names", read.record.OwnerSessionID, ownerSession)
	}
}

// TestLoadSessionJobRecordOwnerJournalTornTailIsReported pins the diagnostic the
// issue asks for on the owner branch: a torn append in the owner's journal is
// reported even though the read still answers.
func TestLoadSessionJobRecordOwnerJournalTornTailIsReported(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 22, 0, 0, 0, time.UTC)

	ancestorStore := openJobJournal(t, schema.SessionWorkDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	writeJobJournalLines(t, schema.SessionWorkDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`"`,
	)

	read, err := LoadSessionJobRecord(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobRecord: %v", err)
	}
	if !read.diagnostics.TornTail {
		t.Fatal("tornTail = false, want the owner journal's unterminated append reported")
	}
}

// TestLoadSessionJobRecordOrphanFinishIsReported pins the lifecycle diagnostic:
// a finish with no preceding start does not describe a whole job, and a reader
// that reported it as complete would present a fragment as history.
func TestLoadSessionJobRecordOrphanFinishIsReported(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(sessionID)
	ended := time.Date(2026, 11, 18, 23, 0, 0, 0, time.UTC)

	writeJobJournalLines(t, schema.SessionWorkDir(stateDir, sessionID),
		`{"kind":"job_finished","seq":1,"ts":"`+ended.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","status":"completed","terminal_generation":"gen_orphan"}`+"\n",
	)

	read, err := LoadSessionJobRecord(stateDir, sessionID, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobRecord: %v", err)
	}
	if !read.diagnostics.IncompleteLifecycle {
		t.Fatal("incompleteLifecycle = false, want the orphan finish reported")
	}
}

// TestRetainedJobReadOutranksOnAuthorityTie pins the tie-break as a rule, so
// the behavior above cannot pass by accident of one fixture. Equal authority
// keeps the row already held unless the incoming row is the only one that
// establishes state; a read that finds nothing never wins.
func TestRetainedJobReadOutranksOnAuthorityTie(t *testing.T) {
	t.Parallel()
	running := func(command string) JobRecordRead {
		return JobRecordRead{
			record: &jobstore.JobRecord{JobID: "job_x", Status: jobstore.StatusRunning, Command: command},
			found:  true,
		}
	}
	terminal := JobRecordRead{
		record: &jobstore.JobRecord{JobID: "job_x", Status: jobstore.StatusCompleted},
		found:  true,
	}
	statusless := JobRecordRead{
		record: &jobstore.JobRecord{JobID: "job_x"},
		found:  true,
	}
	missing := JobRecordRead{}

	if retainedJobReadOutranks(false, running("kept"), false, running("incoming")) {
		t.Fatal("equal authority and equal evidence replaced the row already held: the tie keeps the scoped copy")
	}
	if !retainedJobReadOutranks(false, statusless, false, terminal) {
		t.Fatal("a settled incoming row lost the tie to a statusless one, discarding the only statement of how the job ended")
	}
	if retainedJobReadOutranks(false, terminal, false, running("incoming")) {
		t.Fatal("an unestablished incoming row displaced a settled one on a tie")
	}
	if retainedJobReadOutranks(true, running("owner"), false, terminal) {
		t.Fatal("a non-owner row displaced the owner's row: authority is consulted before evidence")
	}
	if !retainedJobReadOutranks(false, missing, true, running("owner")) {
		t.Fatal("the owner's row lost to an absent one")
	}
}

// TestOwnerSessionFencedPrecedence pins the predicate's own order: an empty
// session is never fenced (there is nothing to look up), the callback answers
// before the disk is consulted, and the durable tombstone answers when no
// callback was supplied.
func TestOwnerSessionFencedPrecedence(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ownerSession := identifier.MustNewSessionID()
	writeSessionTombstone(t, stateDir, ownerSession)

	if OwnerSessionFenced(stateDir, "", func(string) bool { return true }) {
		t.Fatal("an empty session id was fenced: there is no owner to resolve")
	}
	if !OwnerSessionFenced(stateDir, ownerSession, nil) {
		t.Fatal("the tombstoned owner was not fenced: the durable marker outlives the session")
	}
	if OwnerSessionFenced(stateDir, identifier.MustNewSessionID(), nil) {
		t.Fatal("a session with no tombstone was fenced by a nil callback")
	}
	// The callback is consulted even when no tombstone exists, because a
	// deletion in flight is known to the store before the marker lands.
	if !OwnerSessionFenced(stateDir, identifier.MustNewSessionID(), func(string) bool { return true }) {
		t.Fatal("the callback's answer was ignored when no tombstone existed")
	}
}

// An owner's record replaces a forwarded copy; a forwarded copy never replaces
// an owner's record; between records of equal authority the one already merged
// stays.
func TestKeepIncomingDescendantRowDecision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                   string
		seen, existingIsOwner, incomingIsOwner bool
		want                                   bool
	}{
		{name: "first_sight", want: true},
		{name: "owner_replaces_forwarded_copy", seen: true, incomingIsOwner: true, want: true},
		{name: "forwarded_copy_keeps_owner", seen: true, existingIsOwner: true},
		{name: "second_owner_record_keeps_first", seen: true, existingIsOwner: true, incomingIsOwner: true},
		{name: "second_forwarded_copy_keeps_first", seen: true},
	} {
		if got := KeepIncomingDescendantRow(tc.seen, tc.existingIsOwner, tc.incomingIsOwner); got != tc.want {
			t.Errorf("%s: KeepIncomingDescendantRow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestJobOutputTargetPairsPathAndCountRecord pins that the log path and the
// record whose terminal byte count validates it are chosen together: a
// contradictory record contributes neither its explicit path nor its byte count.
func TestJobOutputTargetPairsPathAndCountRecord(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	defaultPath := filepath.Join(schema.SessionWorkDir(stateDir, ownerSession), "jobs", jobID+".log")
	explicitPath := filepath.Join(t.TempDir(), "explicit.log")

	agreeing := &jobstore.JobRecord{JobID: jobID, OwnerSessionID: ownerSession, OutputPath: explicitPath}
	path, checked := JobOutputTarget(stateDir, jobID, ownerSession, agreeing)
	if path != explicitPath || checked != agreeing {
		t.Fatalf("agreeing explicit target = (%q, %p), want (%q, %p)", path, checked, explicitPath, agreeing)
	}

	defaulted := &jobstore.JobRecord{JobID: jobID, OwnerSessionID: ownerSession}
	path, checked = JobOutputTarget(stateDir, jobID, ownerSession, defaulted)
	if path != defaultPath || checked != defaulted {
		t.Fatalf("agreeing default target = (%q, %p), want (%q, %p)", path, checked, defaultPath, defaulted)
	}

	contradictory := &jobstore.JobRecord{JobID: jobID, OwnerSessionID: identifier.MustNewSessionID(), OutputPath: explicitPath, OutputBytes: 999}
	path, checked = JobOutputTarget(stateDir, jobID, ownerSession, contradictory)
	if path != defaultPath || checked != nil {
		t.Fatalf("contradictory target = (%q, %p), want (%q, nil): neither path nor byte count may come from another job's launch", path, checked, defaultPath)
	}

	path, checked = JobOutputTarget(stateDir, jobID, ownerSession, nil)
	if path != defaultPath || checked != nil {
		t.Fatalf("nil record target = (%q, %p), want (%q, nil)", path, checked, defaultPath)
	}
}

func TestListingOverlaysLiveBeforeFilteringAndPaging(t *testing.T) {
	t.Parallel()
	started := time.Unix(100, 0)
	stored := map[string]*jobstore.JobRecord{
		"a": {JobID: "a", Status: jobstore.StatusRunning, StartedAt: started},
		"b": {JobID: "b", Status: jobstore.StatusRunning, StartedAt: started},
		"c": {JobID: "c", Status: jobstore.StatusRunning, StartedAt: started},
		"d": {JobID: "d", Status: jobstore.StatusRunning, StartedAt: started.Add(time.Second)},
	}
	live := map[string]*jobstore.JobRecord{
		"a": {JobID: "a", Status: jobstore.StatusRunning, StartedAt: started, Phase: "busy"},
		"c": {JobID: "c", Status: jobstore.StatusRunning, StartedAt: started, ParentDelegateID: "parent", OwnerSessionID: "child"},
	}
	filter := Filter{Status: jobstore.StatusRunning, Offset: 1, Limit: 1}
	rows := filter.Records(stored, live, "root")
	if !slices.Equal(rows, []*jobstore.JobRecord{stored["d"], live["a"], stored["b"]}) {
		t.Fatalf("listed records = %+v, want newest, live, then stored in ID order", rows)
	}
	page, total := filter.Page(rows)
	if total != 3 || len(page) != 1 || page[0] != live["a"] {
		t.Fatalf("page = %+v of %d, want only the live row of 3", page, total)
	}
}

// TestCovKeepListedJobRow exercises all filter branches of keepListedJobRow.
func TestCovKeepListedJobRow(t *testing.T) {
	t.Parallel()
	sessionID := "sess1"
	owningSession := "sess1"

	// No filter — everything passes.
	rec := &jobstore.JobRecord{JobID: "job1", OwnerSessionID: owningSession}
	if !keepListedJobRow(rec, Filter{}, sessionID) {
		t.Fatal("empty filter should keep record")
	}

	// Nested job from different session, IncludeNested false.
	nested := &jobstore.JobRecord{JobID: "job2", ParentJobID: "parent", OwnerSessionID: "other"}
	if keepListedJobRow(nested, Filter{IncludeNested: false}, sessionID) {
		t.Fatal("nested job from different session should be excluded")
	}
	// Nested job with IncludeNested true.
	if !keepListedJobRow(nested, Filter{IncludeNested: true}, sessionID) {
		t.Fatal("nested job with IncludeNested should be kept")
	}
	// Nested job owned by same session — still kept even without IncludeNested.
	ownNested := &jobstore.JobRecord{JobID: "job3", ParentJobID: "parent", OwnerSessionID: sessionID}
	if !keepListedJobRow(ownNested, Filter{IncludeNested: false}, sessionID) {
		t.Fatal("nested job owned by same session should be kept")
	}

	// Status filter mismatch.
	if keepListedJobRow(rec, Filter{Status: jobstore.StatusRunning}, sessionID) {
		t.Fatal("status mismatch should exclude")
	}
	// Status filter match.
	rec.Status = jobstore.StatusRunning
	if !keepListedJobRow(rec, Filter{Status: jobstore.StatusRunning}, sessionID) {
		t.Fatal("status match should keep")
	}

	// Statuses filter.
	if keepListedJobRow(rec, Filter{Statuses: []jobstore.Status{jobstore.StatusCompleted}}, sessionID) {
		t.Fatal("statuses mismatch should exclude")
	}
	if !keepListedJobRow(rec, Filter{Statuses: []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}}, sessionID) {
		t.Fatal("statuses match should keep")
	}

	// Type filter mismatch.
	delegateType := jobstore.JobType(jobstore.DelegateResourceType)
	if keepListedJobRow(rec, Filter{Type: delegateType}, sessionID) {
		t.Fatal("type mismatch should exclude")
	}
	// Type filter match.
	rec.Type = jobstore.JobShell
	if !keepListedJobRow(rec, Filter{Type: jobstore.JobShell}, sessionID) {
		t.Fatal("type match should keep")
	}

	// Types filter.
	if keepListedJobRow(rec, Filter{Types: []jobstore.JobType{delegateType}}, sessionID) {
		t.Fatal("types mismatch should exclude")
	}
	if !keepListedJobRow(rec, Filter{Types: []jobstore.JobType{jobstore.JobShell, delegateType}}, sessionID) {
		t.Fatal("types match should keep")
	}
}

func TestCovStatusAllowed(t *testing.T) {
	t.Parallel()
	filter := Filter{Statuses: []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}}
	if !filter.Matches(jobstore.StatusRunning, jobstore.JobShell) {
		t.Fatal("running should be allowed")
	}
	if filter.Matches(jobstore.StatusFailed, jobstore.JobShell) {
		t.Fatal("failed should not be allowed")
	}
}

func TestCovTypeAllowed(t *testing.T) {
	t.Parallel()
	filter := Filter{Types: []jobstore.JobType{jobstore.JobShell}}
	if !filter.Matches(jobstore.StatusRunning, jobstore.JobShell) {
		t.Fatal("shell should be allowed")
	}
	delegateType := jobstore.JobType(jobstore.DelegateResourceType)
	if filter.Matches(jobstore.StatusRunning, delegateType) {
		t.Fatal("delegate should not be allowed")
	}
}

// Projected shell and delegate entries use just status and type.
func TestCovStableJobListItemMatches(t *testing.T) {
	t.Parallel()
	status, kind := jobstore.Status("running"), jobstore.JobType("shell")

	// No filter — passes.
	if !(Filter{}).Matches(status, kind) {
		t.Fatal("empty filter should match")
	}

	// Status match.
	if !(Filter{Status: jobstore.StatusRunning}).Matches(status, kind) {
		t.Fatal("status match should pass")
	}

	// Status mismatch.
	if (Filter{Status: jobstore.StatusCompleted}).Matches(status, kind) {
		t.Fatal("status mismatch should fail")
	}

	// Statuses match.
	if !(Filter{Statuses: []jobstore.Status{jobstore.StatusRunning}}).Matches(status, kind) {
		t.Fatal("statuses match should pass")
	}

	// Statuses mismatch.
	if (Filter{Statuses: []jobstore.Status{jobstore.StatusCompleted}}).Matches(status, kind) {
		t.Fatal("statuses mismatch should fail")
	}

	// Type match.
	if !(Filter{Type: jobstore.JobShell}).Matches(status, kind) {
		t.Fatal("type match should pass")
	}

	// Type mismatch.
	delegateType := jobstore.JobType(jobstore.DelegateResourceType)
	if (Filter{Type: delegateType}).Matches(status, kind) {
		t.Fatal("type mismatch should fail")
	}

	// Types match.
	if !(Filter{Types: []jobstore.JobType{jobstore.JobShell}}).Matches(status, kind) {
		t.Fatal("types match should pass")
	}

	// Types mismatch.
	if (Filter{Types: []jobstore.JobType{delegateType}}).Matches(status, kind) {
		t.Fatal("types mismatch should fail")
	}
}

func TestDetailedStatusJobRecords_OmitsLegacyDelegateActivations(t *testing.T) {
	t.Parallel()
	records := DetailedStatus([]*jobstore.JobRecord{{
		JobID:  "job_exhausted",
		Type:   jobstore.JobType(jobstore.DelegateResourceType),
		Status: jobstore.StatusExhausted,
		Reason: "tool_round_budget_exhausted",
	}})
	if len(records) != 0 {
		t.Fatalf("legacy delegate activation records = %+v, want none", records)
	}
}

// TestDefaultJobPhase covers defaultJobPhase's lifecycle, explicit-phase and
// per-type default branches.
func TestDefaultJobPhase(t *testing.T) {
	t.Parallel()
	// Nil record.
	if got := defaultJobPhase(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	// Terminal record.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusCompleted, Type: jobstore.JobShell, Phase: "custom"}); got != "" {
		t.Fatalf("terminal: %q", got)
	}
	// Non-terminal with explicit phase.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusRunning, Phase: "custom"}); got != "custom" {
		t.Fatalf("explicit phase: %q", got)
	}
	// Non-terminal shell, no phase.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusRunning, Type: jobstore.JobShell}); got != "process_running" {
		t.Fatalf("shell no phase: %q", got)
	}
	// Non-terminal, non-shell.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusRunning, Type: jobstore.JobType("other")}); got != "" {
		t.Fatalf("non-shell: %q", got)
	}
}

// TestPublicJobKind covers publicJobKind.
func TestPublicJobKind(t *testing.T) {
	t.Parallel()
	if got := publicJobKind(jobstore.JobShell); got != jobKindShell {
		t.Fatalf("shell: %q", got)
	}
}

// TestProjectJobStatus covers ProjectJobStatus for both terminal and
// non-terminal records, including timestamp precedence and omitted values.
func TestProjectJobStatus(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	started := now.Add(-5 * time.Minute)

	// Terminal record with EndedAt.
	endedAt := now.Add(-1 * time.Minute)
	result := ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_1",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusCompleted,
		StartedAt: started,
		EndedAt:   &endedAt,
		Reason:    "exit_zero",
		ExitCode:  new(0),
	})
	if result.JobID != "job_1" || result.Status != "completed" {
		t.Fatalf("terminal result = %+v", result)
	}
	if result.DurationMS == nil || *result.DurationMS != int64(4*60*1000) {
		t.Fatalf("duration = %v, want 4 min", result.DurationMS)
	}
	if result.Phase != "" {
		t.Fatalf("terminal phase should be empty: %q", result.Phase)
	}
	if result.TranscriptRef != "job:job_1" {
		t.Fatalf("transcript ref = %q", result.TranscriptRef)
	}
	if result.RunningForMS != nil || result.QuietForMS != nil {
		t.Fatalf("terminal clocks should be nil: running=%v quiet=%v", result.RunningForMS, result.QuietForMS)
	}
	if result.EndedAt == nil || *result.EndedAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("ended at = %v", result.EndedAt)
	}
	if result.LastEventAt == nil || *result.LastEventAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("terminal last event at = %v", result.LastEventAt)
	}

	// Non-terminal record with LastActivity.
	lastActivity := now.Add(-30 * time.Second)
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:        "job_2",
		Type:         jobstore.JobShell,
		Status:       jobstore.StatusRunning,
		StartedAt:    started,
		LastActivity: &lastActivity,
	})
	if result.RunningForMS == nil || *result.RunningForMS != int64(5*60*1000) {
		t.Fatalf("running for = %v, want 5 min", result.RunningForMS)
	}
	if result.QuietForMS == nil || *result.QuietForMS != int64(30*1000) {
		t.Fatalf("quiet for = %v, want 30s", result.QuietForMS)
	}
	if result.Phase != "process_running" {
		t.Fatalf("non-terminal shell phase = %q, want process_running", result.Phase)
	}
	if result.EndedAt != nil || result.DurationMS != nil {
		t.Fatalf("running record should omit ended_at and duration_ms: ended=%v duration=%v", result.EndedAt, result.DurationMS)
	}
	if result.LastEventAt == nil || *result.LastEventAt != lastActivity.Format(time.RFC3339Nano) {
		t.Fatalf("running last event at = %v", result.LastEventAt)
	}

	// Non-terminal without LastActivity uses EndedAt for "last".
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_3",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusRunning,
		StartedAt: started,
		EndedAt:   &endedAt,
	})
	if result.QuietForMS == nil {
		t.Fatal("quiet for should not be nil")
	}
	if result.LastEventAt == nil || *result.LastEventAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("ended fallback last event at = %v", result.LastEventAt)
	}

	// Terminal without EndedAt measures duration to now.
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_4",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusCompleted,
		StartedAt: started,
	})
	if result.DurationMS == nil || *result.DurationMS != int64(5*60*1000) {
		t.Fatalf("terminal duration to now = %v, want 5 min", result.DurationMS)
	}
	if result.EndedAt != nil {
		t.Fatalf("missing ended_at should stay nil: %v", result.EndedAt)
	}

	// A live explicit phase takes precedence over the per-type default.
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_5",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusRunning,
		StartedAt: started,
		Phase:     "live_phase",
	})
	if result.Phase != "live_phase" {
		t.Fatalf("live phase = %q, want live_phase", result.Phase)
	}
}

func TestLastActivityProjectionPrefersLiveActivityThenEndedThenStarted(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 1, 15, 10, 30, 0, 123456789, time.UTC)
	ended := started.Add(time.Second)
	live := started.Add(2 * time.Second)
	now := started.Add(3 * time.Second)
	for _, tc := range []struct {
		name string
		rec  *jobstore.JobRecord
		want string
	}{
		{
			name: "live activity",
			rec:  &jobstore.JobRecord{StartedAt: started, EndedAt: &ended, LastActivity: &live},
			want: live.Format(time.RFC3339Nano),
		},
		{
			name: "ended fallback",
			rec:  &jobstore.JobRecord{StartedAt: started, EndedAt: &ended},
			want: ended.Format(time.RFC3339Nano),
		},
		{
			name: "started fallback",
			rec:  &jobstore.JobRecord{StartedAt: started},
			want: started.Format(time.RFC3339Nano),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ProjectJobStatus(now, tc.rec).LastEventAt
			if got == nil || *got != tc.want {
				t.Fatalf("ProjectJobStatus LastEventAt = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestJobStatusArrayArgKeepsOrder(t *testing.T) {
	t.Parallel()
	statuses, err := StatusArrayArg(map[string]any{"k": []any{"completed", "running"}}, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0] != jobstore.StatusCompleted || statuses[1] != jobstore.StatusRunning {
		t.Fatalf("statuses = %v", statuses)
	}
}

func TestJobListFilterFromArgs(t *testing.T) {
	t.Parallel()
	f, err := FilterFromArgs(map[string]any{})
	if err != nil || f.Limit != DefaultListLimit || f.Offset != 0 {
		t.Fatalf("default filter = %+v, err = %v", f, err)
	}
	f, err = FilterFromArgs(map[string]any{"limit": 5, "offset": 10})
	if err != nil || f.Limit != 5 || f.Offset != 10 {
		t.Fatalf("custom filter = %+v, err = %v", f, err)
	}
	f, err = FilterFromArgs(map[string]any{"limit": MaxListLimit + 100})
	if err != nil || f.Limit != MaxListLimit {
		t.Fatalf("clamped limit = %d, err = %v", f.Limit, err)
	}
	if _, err = FilterFromArgs(map[string]any{"limit": 0}); err == nil {
		t.Fatal("expected error for zero limit")
	}
	if _, err = FilterFromArgs(map[string]any{"limit": -1}); err == nil {
		t.Fatal("expected error for negative limit")
	}
	if _, err = FilterFromArgs(map[string]any{"offset": -1}); err == nil {
		t.Fatal("expected error for negative offset")
	}
	f, err = FilterFromArgs(map[string]any{
		"status":              []any{"running", "completed"},
		"type":                []any{"shell"},
		"include_nested":      true,
		"include_descendants": true,
	})
	if err != nil || !reflect.DeepEqual(f.Statuses, []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}) || !reflect.DeepEqual(f.Types, []jobstore.JobType{jobstore.JobShell}) || !f.IncludeNested || !f.IncludeDescendants {
		t.Fatalf("statuses/types filter = %+v, err = %v", f, err)
	}
}

func TestShortTimestamp(t *testing.T) {
	t.Parallel()
	if got := ShortTimestamp(""); got != "" {
		t.Fatalf("empty: %q", got)
	}
	if got := ShortTimestamp("not a timestamp"); got != "" {
		t.Fatalf("invalid: %q", got)
	}
	if got := ShortTimestamp("2026-01-15T10:30:00Z"); got != "2026-01-15 10:30" {
		t.Fatalf("valid: %q", got)
	}
}

func TestClassifyStopOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		previous jobstore.Status
		rec      *jobstore.JobRecord
		want     string
	}{
		{name: "already terminal", previous: jobstore.StatusCompleted, rec: &jobstore.JobRecord{Status: jobstore.StatusCompleted}, want: "already_terminal"},
		{name: "nil record", previous: jobstore.StatusRunning, rec: nil, want: "stop_requested"},
		{name: "non-terminal record", previous: jobstore.StatusRunning, rec: &jobstore.JobRecord{Status: jobstore.StatusRunning}, want: "stop_requested"},
		{name: "cancelled by request", previous: jobstore.StatusRunning, rec: &jobstore.JobRecord{Status: jobstore.StatusCancelled}, want: "cancelled_by_request"},
		{name: "completed during stop", previous: jobstore.StatusRunning, rec: &jobstore.JobRecord{Status: jobstore.StatusCompleted}, want: "completed_during_stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ClassifyStopOutcome(tc.previous, tc.rec); got != tc.want {
				t.Fatalf("ClassifyStopOutcome(%q, %+v) = %q, want %q", tc.previous, tc.rec, got, tc.want)
			}
		})
	}
}

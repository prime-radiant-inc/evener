package jobview

import (
	"os"
	"path/filepath"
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

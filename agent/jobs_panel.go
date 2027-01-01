package agent

import (
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/appwire"
)

// JobOutputPage is a wire payload, so its definition lives in appwire beside
// the evener/jobs/output shape (and under that package's camelCase tag
// carve-out). The alias keeps this package's producer named in domain terms.
type JobOutputPage = appwire.JobOutputPage

// JobActivityJob is the activity-tree job node, aliased here for the same
// reason JobOutputPage is: the wire shape lives in appwire, and evener/jobs/get
// returns exactly it.
type JobActivityJob = appwire.JobActivityJob

// OwnerDeletionFence reports whether the session whose journal and output log a
// retained read would resolve by identifier is already fenced for deletion.
//
// It exists because deletion is recorded in two places at two different times.
// A hub's deletion store knows about a generation the moment it begins, before
// any file on disk changes, and the tombstone a removed session leaves beside
// its metadata outlives the session itself. A reader that consulted only one of
// them would either open a session that is going away or miss one that is gone.
type OwnerDeletionFence = jobview.OwnerDeletionFence

// JobOutputPage reads lossless output from the live owner or its durable log.
// found=false means the job does not exist; unreadable output is an error.
// The response carries the job's owner-authoritative projection in Job, the
// same shape evener/jobs/get returns, so a reader of the tail also holds
// the status/settlement facts in one call. The record the page read already
// resolved is the projection's source; a forwarded copy's launch facts
// belong to another job's launch and never ride the projection.
func (s *Session) JobOutputPage(jobID string, beforeBytes *int64, maxBytes int64) (JobOutputPage, bool, error) {
	if s == nil || s.jobManager == nil {
		return JobOutputPage{}, false, nil
	}
	page, rec, found, err := s.jobManager.readOutputPage(jobID, beforeBytes, jobview.ClampPageBytes(maxBytes))
	wirePage, found, err := jobview.OutputPageResult(page, found, err)
	if err == nil && found {
		// The same projection rule jobs/get applies: a record whose owner claim the
		// job ID contradicts states another job's launch, so its facts never ride
		// the wire. A live record also carries no terminal byte count yet (the
		// manager sets OutputBytes at settlement), but the page this rider rides
		// just measured the log, so the projection states that count — a card
		// showing "N bytes" agrees with its own page.
		job := jobview.ActivityJob(jobRecordForProjection(rec), appwire.Ref{SourceID: "local", ThreadID: rec.OwnerSessionID}.String())
		if !rec.Status.IsTerminal() {
			job.OutputBytes = wirePage.TotalBytes
		}
		wirePage.Job = &job
	}
	return wirePage, found, err
}

// ErrJobScopeUnresolved reports a saved-job read that could not establish the
// job's ABSENCE. The requested session's journal ends in an unterminated append
// and nothing in its intact prefix mentions the job, so the torn line could be
// that job's own record. Absence is a claim about the whole journal, and a scan
// that stopped short of one cannot make it.
//
// It is retryable rather than permanent: the append may complete, and the next
// read then answers normally. Callers must not turn it into "job not found",
// which asserts the job does not exist.
var ErrJobScopeUnresolved = jobview.ErrJobScopeUnresolved

// ErrJobStatusUnresolved reports a saved-job read whose selected record states a
// NONTERMINAL status that this journal cannot vouch for, because its scan stopped
// at durable corruption. The decoded prefix proves the job exists and where it
// ran; it does not prove the job is still running, since the finish may be the
// very line that failed to decode.
//
// Returning the prefix's running row with a nil error would assert an end state
// the scan never saw. Reporting unavailable says what is true: the history
// exists and its outcome is unreadable. It is not not-found — the job was found.
var ErrJobStatusUnresolved = jobview.ErrJobStatusUnresolved

// jobRecordForProjection returns the record to project onto the wire, with the
// launch facts withheld from one whose owner claim contradicts the validated
// identifier.
//
// Such a record was folded from a start that described some other session's
// launch. Its STATUS is still this job's best surviving evidence — the prefix it
// came from is what proved the scope the row is served under — but the facts
// that start declared about WHAT WAS LAUNCHED are another job's, and a pane that
// showed them would label this job's recovered output with the wrong command.
//
// The fields withheld are exactly the ones the retained read refuses to COPY
// from a contradictory start, so there is one rule about what a contradiction may
// say: that guard keeps it out of another record, this keeps it off the wire. Both
// consult jobview.OwnerClaimContradicts rather than a second predicate.
//
// StartedAt and OutputPath are deliberately KEPT. They are facts about this job's
// run and its bytes, not about which command produced them: output routing
// ignores a contradictory path anyway, and blanking StartedAt would tell the pane
// the job has no start time when its own event carries one.
//
// OutputBytes is NOT kept. A terminal count describes one specific log, and this
// record's path is the one the page reader discards as contradictory: its path
// reaches another job's bytes, and the read serves the default log under the
// validated owner instead. Projecting the discarded count would describe a file
// this read never opens.
func jobRecordForProjection(rec *jobstore.JobRecord) *jobstore.JobRecord {
	if rec == nil || !jobview.OwnerClaimContradicts(rec) {
		return rec
	}
	withheld := rec.Clone()
	withheld.Type = ""
	withheld.Command = ""
	withheld.Task = ""
	withheld.Description = ""
	withheld.OutputBytes = 0
	return withheld
}

// jobReadError translates the reader's structural sentinels into the wire
// errors a caller can act on. A scope that a torn append left unresolved is
// UNAVAILABLE, not not-found: the scan could not establish absence, and the
// next read may answer normally once the append completes.
func jobReadError(jobID string, err error) error {
	if errors.Is(err, ErrJobScopeUnresolved) || errors.Is(err, ErrJobStatusUnresolved) {
		return appwire.Unavailable(fmt.Sprintf("job %q: %v", jobID, err))
	}
	return err
}

// LoadSessionJobOutputPage reads a coherent page from a local saved job.
// It is read-only and uses the same selectors and errors as the live producer.
//
// The record is resolved owner-authoritatively (see jobview.LoadSessionJobRecord), and
// the log is read from where the session that RAN the job wrote it rather than
// from the session that was asked. A log owned by a fenced session (see
// OwnerDeletionFence; a nil fence checks only durable tombstones) is not
// opened: the bytes belong to a session that is going away, and serving them
// through the asking session's ref would outlive that deletion. found=false is
// the answer because the fenced owner's state is not this read's to state.
func LoadSessionJobOutputPage(stateDir, sessionID, jobID string, beforeBytes *int64, maxBytes int64, fence OwnerDeletionFence) (JobOutputPage, bool, error) {
	read, err := jobview.LoadSessionJobRecord(stateDir, sessionID, jobID, fence)
	if err != nil {
		return JobOutputPage{}, false, jobReadError(jobID, err)
	}
	if !read.Found() {
		return JobOutputPage{}, false, nil
	}
	logOwner := jobview.RetainedJobOwnerSession(jobID, read)
	if logOwner != "" && logOwner != sessionID && jobview.OwnerSessionFenced(stateDir, logOwner, fence) {
		return JobOutputPage{}, false, nil
	}
	outPath := jobview.JobRecordOutputPath(stateDir, jobID, logOwner, read.Record())
	// The terminal byte count describes ONE log. A record whose owner claim the
	// job ID contradicts states a path this read discards above, so its count
	// belongs to a file that is never opened here; enforcing it against the
	// default log under the validated owner would refuse this job's own bytes.
	recordForOutputCheck := read.Record()
	if jobview.OwnerClaimContradicts(recordForOutputCheck) {
		recordForOutputCheck = nil
	}
	page, err := jobview.ReadOutputPage(outPath, recordForOutputCheck, beforeBytes, jobview.ClampPageBytes(maxBytes))
	wirePage, found, err := jobview.OutputPageResult(page, true, err)
	// The rider is the get read's projection under the same two rules it applies:
	// launch facts are withheld from a contradictory record, and the validated
	// identifier — not the record's own claim — names the owner. A status the
	// durable history left unestablished omits the rider entirely: the bytes
	// that landed stay readable, and a fragment of a record is not a basis for
	// asserting the job is running.
	if err == nil && found && !read.StatusUnreadable() {
		job := jobview.ActivityJob(jobRecordForProjection(read.Record()), appwire.Ref{SourceID: "local", ThreadID: sessionID}.String())
		job.OwnerSessionID = logOwner
		wirePage.Job = &job
	}
	return wirePage, found, err
}

// JobGet resolves one job's record — the running record when the job is live,
// else the store's folded record — and projects it into the activity-tree job
// shape, including the untruncated command. found=false means no job with that
// id exists.
func (s *Session) JobGet(jobID string) (JobActivityJob, bool, error) {
	if s == nil || s.jobManager == nil {
		return JobActivityJob{}, false, nil
	}
	_, rec, err := s.jobManager.recordForRead(jobID)
	if err != nil {
		return JobActivityJob{}, false, err
	}
	if rec == nil {
		return JobActivityJob{}, false, nil
	}
	ownerRef := appwire.Ref{SourceID: "local", ThreadID: rec.OwnerSessionID}.String()
	return jobview.ActivityJob(rec, ownerRef), true, nil
}

// LoadSessionJobGet reads one local session's durable job history and projects
// one job's record, for the hub's past-session fallback. It is read-only.
// found=false means no job with that id exists.
//
// The record is resolved owner-authoritatively (see jobview.LoadSessionJobRecord): when
// the job ID names an owner other than sessionID, the owner's record wins, and
// sessionID's copy is used only when the owner's journal holds none. A fenced
// owner (see OwnerDeletionFence; a nil fence checks only durable tombstones)
// is not consulted, so the asking session's own copy answers — the same
// fallback a dead descendant's ancestor relies on.
//
// OwnerRef echoes the ref the caller ASKED about, and OwnerSessionID names the
// session that actually owns the job. The two are deliberately different
// questions: a client opens a job under the pane's ref and rejects a response
// whose ref does not match what it requested, so answering with the owner's ref
// there would discard the command and terminal status this read exists to
// recover. The owner's identity is not lost — it rides OwnerSessionID, the field
// that means it.
func LoadSessionJobGet(stateDir, sessionID, jobID string, fence OwnerDeletionFence) (JobActivityJob, bool, error) {
	read, err := jobview.LoadSessionJobRecord(stateDir, sessionID, jobID, fence)
	if err != nil {
		return JobActivityJob{}, false, jobReadError(jobID, err)
	}
	if !read.Found() {
		return JobActivityJob{}, false, nil
	}
	// A decode reached this job but durable corruption left its status
	// unestablished: the row proves the job exists, not that it is still running.
	// Report that as unavailable rather than as a running job. Output paging is
	// deliberately NOT gated on this — the bytes that landed are still readable,
	// and reading them is how a person establishes what happened.
	if read.StatusUnreadable() {
		return JobActivityJob{}, false, jobReadError(jobID, ErrJobStatusUnresolved)
	}
	ownerRef := appwire.Ref{SourceID: "local", ThreadID: sessionID}.String()
	job := jobview.ActivityJob(jobRecordForProjection(read.Record()), ownerRef)
	// The fold states no owner for a finish-only journal and a contradictory one
	// for a fallback start; the validated identifier states the truth.
	job.OwnerSessionID = jobview.RetainedJobOwnerSession(jobID, read)
	return job, true, nil
}

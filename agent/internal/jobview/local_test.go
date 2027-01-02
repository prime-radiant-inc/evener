package jobview

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func TestLocateLocalJobCurrentProjectWins(t *testing.T) {
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, current, owner, jobID, "/decoy/current.log", "current\n", false)

	oldOpen := openLocalJobProjectDirectory
	openLocalJobProjectDirectory = func(string) (localJobProjectDirectory, error) {
		t.Fatal("unexpected enumeration of sibling projects")
		return nil, nil
	}
	t.Cleanup(func() { openLocalJobProjectDirectory = oldOpen })

	if _, err := locateLocalJob(current, "job_legacy"); !errors.Is(err, identifier.ValidateJobID("job_legacy")) {
		t.Fatalf("invalid job ID: %v", err)
	}
	location, err := locateLocalJob(current, jobID)
	if err != nil {
		t.Fatalf("locate current job: %v", err)
	}
	if location.StateDir != current || location.OwnerSessionID != owner || location.Record.JobID != jobID {
		t.Fatalf("location = %+v", location)
	}
}

func TestLocateLocalJobFindsExactOwnerInSiblingProject(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	sibling := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, sibling, owner, jobID, "/decoy/sibling.log", "sibling\n", false)

	location, err := locateLocalJob(current, jobID)
	if err != nil {
		t.Fatalf("locate sibling job: %v", err)
	}
	if location.StateDir != sibling || location.OwnerSessionID != owner || location.Record.JobID != jobID {
		t.Fatalf("location = %+v", location)
	}
}

func TestLocateLocalJobRejectsAmbiguousSiblingOwners(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	first := jobtest.Bucket(t, stateHome, "first-0000000003")
	second := jobtest.Bucket(t, stateHome, "second-0000000004")
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, first, owner, jobID, "/decoy/first.log", "first\n", false)
	jobtest.Seed(t, second, owner, jobID, "/decoy/second.log", "second\n", false)

	_, err := locateLocalJob(current, jobID)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("locate duplicate job error = %v, want ambiguous", err)
	}
}

func TestLocateLocalJobReturnsLimitExceededEvenAfterPartialMatch(t *testing.T) {
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	matchProject := "match-0000000005"
	matchBucket := jobtest.Bucket(t, stateHome, matchProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, matchBucket, owner, jobID, "/decoy/match.log", "match\n", false)

	entries := make([]fs.DirEntry, 0, 257)
	entries = append(entries, localJobDirEntry{name: matchProject, dir: true})
	for i := 1; i < 257; i++ {
		entries = append(entries, localJobDirEntry{name: fmt.Sprintf("p%03d-0000000000", i), dir: true})
	}
	reader := &localJobDirReader{entries: entries}
	oldOpen := openLocalJobProjectDirectory
	openLocalJobProjectDirectory = func(path string) (localJobProjectDirectory, error) {
		want := filepath.Join(stateHome, "evener", "projects")
		if path != want {
			t.Fatalf("projects path = %q, want %q", path, want)
		}
		return reader, nil
	}
	t.Cleanup(func() { openLocalJobProjectDirectory = oldOpen })

	_, err := locateLocalJob(current, jobID)
	if err == nil || !strings.HasPrefix(err.Error(), "lookup_limit_exceeded:") {
		t.Fatalf("locate bounded job error = %v, want lookup_limit_exceeded", err)
	}
	if reader.readCounts[len(reader.readCounts)-1] != 1 {
		t.Fatalf("ReadDir calls = %v, want one-entry sentinel last", reader.readCounts)
	}
	if !reader.closed {
		t.Fatal("project directory was not closed")
	}
}

func TestLocateLocalJobReturnsMatchAtExactLimit(t *testing.T) {
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	matchProject := "match-0000000005"
	matchBucket := jobtest.Bucket(t, stateHome, matchProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, matchBucket, owner, jobID, "/decoy/match.log", "match\n", false)

	entries := make([]fs.DirEntry, 0, localJobProjectLookupLimit)
	entries = append(entries, localJobDirEntry{name: matchProject, dir: true})
	for i := 1; i < localJobProjectLookupLimit; i++ {
		entries = append(entries, localJobDirEntry{name: fmt.Sprintf("p%03d-0000000000", i), dir: true})
	}
	reader := &localJobDirReader{entries: entries}
	oldOpen := openLocalJobProjectDirectory
	openLocalJobProjectDirectory = func(string) (localJobProjectDirectory, error) { return reader, nil }
	t.Cleanup(func() { openLocalJobProjectDirectory = oldOpen })

	location, err := locateLocalJob(current, jobID)
	if err != nil {
		t.Fatalf("locate exact-limit match: %v", err)
	}
	if location.StateDir != matchBucket || location.Record.JobID != jobID {
		t.Fatalf("location = %+v", location)
	}
	if got := reader.readCounts; len(got) != 2 || got[0] != localJobProjectLookupLimit || got[1] != 1 {
		t.Fatalf("ReadDir calls = %v, want bounded prefix and one sentinel", got)
	}
	if !reader.closed {
		t.Fatal("project directory was not closed")
	}
}

// scriptedLocalJobDirReader answers each ReadDir call with the next scripted
// step, and fails the test on a call past the script: a sweep that lost a guard
// would otherwise keep reading.
type scriptedLocalJobDirReader struct {
	t     *testing.T
	steps []func(n int) ([]fs.DirEntry, error)
	reads int
}

func (r *scriptedLocalJobDirReader) ReadDir(n int) ([]fs.DirEntry, error) {
	if r.reads >= len(r.steps) {
		r.t.Fatalf("directory read %d is past the refusal expected after %d", r.reads+1, len(r.steps))
	}
	r.reads++
	return r.steps[r.reads-1](n)
}

func (r *scriptedLocalJobDirReader) Close() error { return nil }

// The sweep of sibling projects refuses a directory reader that breaks its
// contract, at the read that breaks it.
func TestLocateLocalJobRefusesAMisbehavingDirectoryReader(t *testing.T) {
	errRead := errors.New("scripted read failure")
	entries := func(extra int) func(int) ([]fs.DirEntry, error) {
		return func(n int) ([]fs.DirEntry, error) {
			out := make([]fs.DirEntry, n+extra)
			for i := range out {
				out[i] = localJobDirEntry{name: fmt.Sprintf("p%03d-0000000000", i), dir: true}
			}
			return out, nil
		}
	}
	none := func(err error) func(int) ([]fs.DirEntry, error) {
		return func(int) ([]fs.DirEntry, error) { return nil, err }
	}
	for _, tc := range []struct {
		name    string
		steps   []func(int) ([]fs.DirEntry, error)
		wantErr error
	}{
		{"more entries than requested", []func(int) ([]fs.DirEntry, error){entries(1)}, nil},
		{"no entries and no end", []func(int) ([]fs.DirEntry, error){none(nil)}, nil},
		{"read failure", []func(int) ([]fs.DirEntry, error){none(errRead)}, errRead},
		{"read failure past the limit", []func(int) ([]fs.DirEntry, error){entries(0), none(errRead)}, errRead},
		{"no entries and no end past the limit", []func(int) ([]fs.DirEntry, error){entries(0), none(nil)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := jobtest.Bucket(t, t.TempDir(), jobtest.CurrentProject)
			jobID := identifier.MustNewJobID(identifier.MustNewSessionID())
			reader := &scriptedLocalJobDirReader{t: t, steps: tc.steps}
			oldOpen := openLocalJobProjectDirectory
			openLocalJobProjectDirectory = func(string) (localJobProjectDirectory, error) { return reader, nil }
			t.Cleanup(func() { openLocalJobProjectDirectory = oldOpen })

			_, err := locateLocalJob(current, jobID)
			// Not-found would tell the caller the sweep finished.
			if err == nil || errors.Is(err, ErrNotFound) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("err = %v, want a refusal wrapping %v", err, tc.wantErr)
			}
			if reader.reads != len(tc.steps) {
				t.Fatalf("directory reads = %d, want %d", reader.reads, len(tc.steps))
			}
		})
	}
}

func TestLocateLocalJobFlatStateDirDoesNotSearchSiblings(t *testing.T) {
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	oldOpen := openLocalJobProjectDirectory
	openLocalJobProjectDirectory = func(string) (localJobProjectDirectory, error) {
		t.Fatal("flat state dir enumerated siblings")
		return nil, nil
	}
	t.Cleanup(func() { openLocalJobProjectDirectory = oldOpen })

	_, err := locateLocalJob(flat, jobID)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("flat locate error = %v, want job not found", err)
	}
}

func TestLocateLocalJobDoesNotReadUnrelatedSessionStores(t *testing.T) {
	t.Parallel()
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	unrelated := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	path := filepath.Join(schema.SessionWorkDir(flat, unrelated), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{corrupt middle record}\n{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := locateLocalJob(flat, jobID)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("exact-owner locate error = %v, want job not found", err)
	}
}

func TestLocateLocalJob_LegacyNamedSiblingBucket(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	// "0123456789abcdef": no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it.
	legacy := jobtest.Bucket(t, stateHome, "0123456789abcdef")
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, legacy, owner, jobID, "", "legacy job output\n", true)

	loc, err := locateLocalJob(current, jobID)
	if err != nil {
		t.Fatalf("job in legacy-named sibling bucket not found: %v", err)
	}
	if filepath.Base(loc.StateDir) != "0123456789abcdef" {
		t.Fatalf("located job in %q, want legacy bucket 0123456789abcdef", filepath.Base(loc.StateDir))
	}
}

type localJobDirEntry struct {
	name string
	dir  bool
	mode fs.FileMode
}

func (e localJobDirEntry) Name() string               { return e.name }
func (e localJobDirEntry) IsDir() bool                { return e.dir }
func (e localJobDirEntry) Type() fs.FileMode          { return e.mode }
func (e localJobDirEntry) Info() (fs.FileInfo, error) { return nil, unusedInfoError{} }

type unusedInfoError struct{}

func (unusedInfoError) Error() string { return "Info must not be called" }

type localJobDirReader struct {
	entries    []fs.DirEntry
	readCounts []int
	closed     bool
}

func (r *localJobDirReader) ReadDir(n int) ([]fs.DirEntry, error) {
	r.readCounts = append(r.readCounts, n)
	if len(r.entries) == 0 {
		return nil, io.EOF
	}
	take := min(n, len(r.entries))
	entries := append([]fs.DirEntry(nil), r.entries[:take]...)
	r.entries = r.entries[take:]
	return entries, nil
}

func (r *localJobDirReader) Close() error {
	r.closed = true
	return nil
}

func TestLocateLocalJob_StraySiblingDirDoesNotBreakLookup(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	// Real target: a valid sibling bucket with the job.
	sibling := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, sibling, owner, jobID, "", "sibling job output\n", true)

	// Stray: a directory under projects/ with no jobs.jsonl at all.
	_ = jobtest.Bucket(t, stateHome, "stray-dir-no-jobs")

	loc, err := locateLocalJob(current, jobID)
	if err != nil {
		t.Fatalf("stray sibling dir broke lookup: %v", err)
	}
	if filepath.Base(loc.StateDir) != jobtest.SiblingProject {
		t.Fatalf("located job in %q, want %q", filepath.Base(loc.StateDir), jobtest.SiblingProject)
	}
}

func TestLocateLocalJob_CorruptSiblingDirDoesNotBreakLookup(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	// Real target: a valid sibling bucket with the job.
	sibling := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, sibling, owner, jobID, "", "sibling job output\n", true)

	// Corrupt sibling: a directory with a corrupt jobs.jsonl for the SAME
	// owner session (so findLocalJobInProject tries to read it). The file
	// exists but contains invalid JSON, which ReadEvents reports as an error.
	corruptDir := jobtest.Bucket(t, stateHome, "corrupt-bucket")
	corruptPath := filepath.Join(schema.SessionWorkDir(corruptDir, owner), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, []byte("NOT VALID JSON\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	loc, err := locateLocalJob(current, jobID)
	if err != nil {
		t.Fatalf("corrupt sibling dir broke lookup: %v", err)
	}
	if filepath.Base(loc.StateDir) != jobtest.SiblingProject {
		t.Fatalf("located job in %q, want %q", filepath.Base(loc.StateDir), jobtest.SiblingProject)
	}
}

func TestLocateLocalJob_CorruptSiblingDirSurfacesErrorWhenTargetNotFound(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)

	// The ONLY bucket with the target job is corrupt: its jobs.jsonl exists but
	// contains invalid JSON. ReadEvents returns an error (not nil,nil) for
	// corrupt content, so findLocalJobInProject returns an error.
	corruptDir := jobtest.Bucket(t, stateHome, "corrupt-only-bucket")
	corruptPath := filepath.Join(schema.SessionWorkDir(corruptDir, owner), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, []byte("NOT VALID JSON\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := locateLocalJob(current, jobID)
	if err == nil {
		t.Fatal("expected error for corrupt-only sibling, got nil")
	}
	var syntax *json.SyntaxError
	if errors.Is(err, ErrNotFound) || !errors.As(err, &syntax) {
		t.Fatalf("error does not surface corruption: %v", err)
	}
}

// TestFindLocalJobInProject_CorruptRecord covers the corrupt-record path
// where record coordinates don't match.
func TestFindLocalJobInProject_CorruptRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	owner := identifier.MustNewSessionID()
	otherOwner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	// Write a jobs.jsonl under the owner's session dir, but with a record
	// whose OwnerSessionID field doesn't match the owner we query with.
	jobsPath := filepath.Join(schema.SessionWorkDir(dir, owner), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(jobsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.OpenNoSync(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: jobID,
		Type: jobstore.JobShell, OwnerSessionID: otherOwner,
		VisibleToSession: otherOwner, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// Now look for the job under the original owner — the record will be
	// found by jobID but have a mismatched OwnerSessionID.
	_, found, err := findLocalJobInProject(dir, owner, jobID)
	if err == nil {
		t.Fatal("expected corrupt-record error")
	}
	if found {
		t.Fatal("expected found=false for corrupt record")
	}
}

func TestLocateLocalJob_InvalidBucketDir(t *testing.T) {
	t.Parallel()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	_, err := locateLocalJob(filepath.Join(t.TempDir(), "invalid"), jobID)
	if err == nil {
		t.Fatal("expected error for job lookup in non-project dir")
	}
}

// TestLocateLocalJob_OpenError covers the open-projects-directory error
// path.
func TestLocateLocalJob_OpenError(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)

	// Make the projects directory inaccessible by making it a file.
	projectsPath := filepath.Join(stateHome, "evener", "projects")
	if err := os.RemoveAll(projectsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectsPath, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := locateLocalJob(current, jobID)
	if err == nil {
		t.Fatal("expected error for open failure")
	}
}

// TestFinishLocalJobLookup covers both branches of finishLocalJobLookup.
func TestFinishLocalJobLookup(t *testing.T) {
	t.Parallel()
	// Found: returns match.
	loc := localJobLocation{StateDir: "/some/dir"}
	got, err := finishLocalJobLookup(loc, true, nil, "job1")
	if err != nil || got.StateDir != "/some/dir" {
		t.Fatalf("found: got=%v err=%v", got, err)
	}
	// Not found: returns job-not-found error.
	_, err = finishLocalJobLookup(localJobLocation{}, false, nil, "job1")
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("not found: expected job-not-found, got %v", err)
	}
}

func TestLocateLocalJob_NonProjectDirError(t *testing.T) {
	t.Parallel()
	bucket := jobtest.Bucket(t, t.TempDir(), "invalid bucket")
	jobID := identifier.MustNewJobID(identifier.MustNewSessionID())
	if _, err := locateLocalJob(bucket, jobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent job in legacy bucket: %v", err)
	}
}

// TestLocateLocalJob_RejectsSymlinkedSessionsDir asserts that locateLocalJob
// does not find a job through a symlinked sessions/ directory. Today
// findLocalJobInProject builds jobsDir (stateDir/sessions/owner) and reads
// jobs.jsonl through the symlink, so a job from outside the state root
// surfaces via job:<id> reads.
func TestLocateLocalJob_RejectsSymlinkedSessionsDir(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	bucket := jobtest.Bucket(t, stateHome, "test-0123456789")
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)

	// Seed a job in an outside dir.
	outside := t.TempDir()
	jobtest.Seed(t, outside, owner, jobID, "/decoy/outside.log", "outside\n", false)

	// Replace the bucket's sessions/ with a symlink to the outside dir.
	if err := os.RemoveAll(filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "sessions"), filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}

	// locateLocalJob should NOT find the job through the symlinked sessions/.
	_, err := locateLocalJob(bucket, jobID)
	if err == nil {
		t.Fatal("locateLocalJob found a job through a symlinked sessions/ dir; should reject")
	}
}

// TestLocateLocalJob_SymlinkedSiblingBucketSurfacesJobNotFound asserts that
// a lookup for a nonexistent job with an UNRELATED symlinked sibling bucket
// returns "job not found" — not the symlink rejection error from the sibling.
// The symlink guards make findLocalJobInProject return a non-nil
// "symlinks are not allowed" error for a symlinked sessions/ in a non-target
// bucket; the retainedErr mechanism retains it and surfaces it
// instead of the honest "job not found" result, masking the real outcome
// with a misleading message.
func TestLocateLocalJob_SymlinkedSiblingBucketSurfacesJobNotFound(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)

	// Sibling bucket with symlinked sessions/ pointing outside.
	siblingBucket := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	outside := t.TempDir()
	outsideSessions := filepath.Join(outside, "sessions")
	if err := os.MkdirAll(outsideSessions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(siblingBucket, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSessions, filepath.Join(siblingBucket, "sessions")); err != nil {
		t.Fatal(err)
	}

	// The job does NOT exist anywhere. The lookup should return "job not
	// found", not the symlink error from the unrelated sibling bucket.
	_, err := locateLocalJob(current, jobID)
	if err == nil {
		t.Fatal("expected error for nonexistent job, got nil")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected job-not-found error for nonexistent job with unrelated symlinked sibling, got: %v", err)
	}
}

// TestLocateLocalJob_SymlinkedTargetBucketStillSurfacesSymlinkError asserts
// that when the symlinked sibling bucket DOES contain the target job, the
// symlink error is still surfaced — the fix must only classify symlink errors
// from non-target buckets as skip-worthy, not suppress them everywhere.
func TestLocateLocalJob_SymlinkedTargetBucketStillSurfacesSymlinkError(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)

	// Seed the target job in an outside dir, then symlink sessions/ to it.
	outside := t.TempDir()
	jobtest.Seed(t, outside, owner, jobID, "/decoy/outside.log", "outside\n", false)

	siblingBucket := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	if err := os.RemoveAll(filepath.Join(siblingBucket, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "sessions"), filepath.Join(siblingBucket, "sessions")); err != nil {
		t.Fatal(err)
	}

	// The target IS in the symlinked bucket. The symlink error must be
	// surfaced, not suppressed — the symlink guard protects against reads
	// outside the state root.
	_, err := locateLocalJob(current, jobID)
	if err == nil {
		t.Fatal("expected symlink error for target in symlinked bucket, got nil")
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("symlink rejected as missing, got: %v", err)
	}
}

// TestLocateLocalJob_FIFOJournalRejectedWithoutBlocking asserts that a FIFO at
// the job journal path is rejected without blocking. Pre-fix: jobstore.ReadEvents
// opens the journal with a plain os.Open which blocks on a FIFO indefinitely;
// symlinkErrorDeep checks symlinks but a FIFO is a non-symlink non-regular
// entry that passes the symlink check. Post-fix: the journal is Lstat'd and
// required to be a regular file before ReadEvents is called, so the FIFO is
// rejected quickly without blocking.
func TestLocateLocalJob_FIFOJournalRejectedWithoutBlocking(t *testing.T) {
	t.Parallel()
	sh := t.TempDir()
	bucket := filepath.Join(sh, "evener", "projects", jobtest.CurrentProject)
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "MARKER\n", true)

	// Replace the journal with a FIFO.
	journalPath := filepath.Join(schema.SessionWorkDir(bucket, owner), "jobs.jsonl")
	if err := os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("mkfifo", journalPath).Run(); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	// Run the lookup under a bounded timeout so a hang FAILS FAST instead
	// of hanging the test suite. The pre-fix code blocks on os.Open(FIFO).
	done := make(chan error, 1)
	go func() {
		_, err := locateLocalJob(bucket, jobID)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("locateLocalJob blocked on a FIFO journal for 5s; the " +
			"journal must be Lstat'd and required to be a regular file " +
			"before ReadEvents opens it")
	}
}

// TestLocateLocalJobRetainedTarget_FIFOOutputRejectedWithoutBlocking asserts
// the same regular-file guard on the job output file path.
func TestLocateLocalJobRetainedTarget_FIFOOutputRejectedWithoutBlocking(t *testing.T) {
	t.Parallel()
	sh := t.TempDir()
	bucket := filepath.Join(sh, "evener", "projects", jobtest.CurrentProject)
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "MARKER\n", true)

	// Replace the output file with a FIFO.
	outputPath := filepath.Join(schema.SessionWorkDir(bucket, owner), "jobs", jobID+".log")
	if err := os.Remove(outputPath); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("mkfifo", outputPath).Run(); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := LocateRetainedTarget(bucket, jobID)
		done <- err
	}()
	select {
	case err := <-done:
		_ = err // returned without blocking — pass
	case <-time.After(5 * time.Second):
		t.Fatal("LocateRetainedTarget blocked on a FIFO output " +
			"file for 5s; the output path must be Lstat'd and required " +
			"to be a regular file before reading")
	}
}

func TestFindLocalJobInProject_NonErrNotExistLstatSurfaces(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	bucket := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)

	// Make the owner sessions dir a regular FILE so Lstat of the journal path
	// below it returns ENOTDIR — a non-ErrNotExist error that must propagate.
	ownerDir := schema.SessionWorkDir(bucket, owner) // <bucket>/sessions/<owner>
	if err := os.MkdirAll(filepath.Dir(ownerDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownerDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, found, err := findLocalJobInProject(bucket, owner, jobID)
	if err == nil {
		t.Fatalf("findLocalJobInProject masked a non-ErrNotExist Lstat error as not-found (found=%v); expected a propagated 'stat journal' error", found)
	}
	if found {
		t.Fatal("expected found=false, got true")
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("expected error wrapping the journal Lstat failure ('stat journal'), got: %v", err)
	}
}

func TestLocateLocalJobRetainedTarget_OutputNotRegularRejected(t *testing.T) {
	t.Parallel()
	sh := t.TempDir()
	bucket := filepath.Join(sh, "evener", "projects", jobtest.CurrentProject)
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "MARKER\n", true)

	// Replace the output file with a directory: non-symlink (passes
	// symlinkErrorDeep) but non-regular (caught by the IsRegular guard).
	outputPath := filepath.Join(schema.SessionWorkDir(bucket, owner), "jobs", jobID+".log")
	if err := os.Remove(outputPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outputPath, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := LocateRetainedTarget(bucket, jobID)
	if err == nil {
		t.Fatal("accepted a non-regular output")
	}
}

func TestLocateLocalJob_SymlinkedCurrentBucketDirRejected(t *testing.T) {
	t.Parallel()
	bucket := jobtest.Bucket(t, t.TempDir(), jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "MARKER\n", true)

	// Move the real bucket dir and replace it with a symlink.
	realDir := filepath.Join(t.TempDir(), "real-bucket")
	if err := os.Rename(bucket, realDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, bucket); err != nil {
		t.Fatal(err)
	}

	// locateLocalJob should return an error — the symlinked bucket dir must
	// not be searched.
	_, err := locateLocalJob(bucket, jobID)
	if err == nil {
		t.Fatal("locateLocalJob found a job through a symlinked bucket dir; " +
			"the bucket dir is a symlink and must not be searched")
	}
}

func TestActivityOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		status   jobstore.Status
		terminal bool
		outcome  string
	}{
		{status: jobstore.StatusRunning},
		{status: jobstore.StatusFailed, terminal: true, outcome: "failure"},
		{status: jobstore.StatusCommandExitedNonzero, terminal: true, outcome: "failure"},
		{status: jobstore.StatusCommandKilled, terminal: true, outcome: "failure"},
		{status: jobstore.StatusExhausted, terminal: true, outcome: "failure"},
		{status: jobstore.StatusCompleted, terminal: true, outcome: "success"},
		{status: jobstore.StatusCancelled, terminal: true, outcome: "neutral"},
		{status: jobstore.StatusStopped, terminal: true, outcome: "neutral"},
	} {
		terminal, outcome := ActivityOutcome(test.status)
		if terminal != test.terminal || outcome != test.outcome {
			t.Fatalf("activityOutcome(%q) = (%t,%q), want (%t,%q)", test.status, terminal, outcome, test.terminal, test.outcome)
		}
	}
}

func TestProjectActivityJobStampsLastOutputAt(t *testing.T) {
	t.Parallel()
	last := time.Date(2026, 8, 5, 15, 2, 11, 0, time.UTC)
	job := ActivityJob(&jobstore.JobRecord{
		JobID: "job_live", Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		Description: "make test-web", StartedAt: last.Add(-4 * time.Minute), LastActivity: &last,
	}, "ref_root")
	if job.LastOutputAt != "2026-08-05T15:02:11Z" {
		t.Fatalf("LastOutputAt=%q", job.LastOutputAt)
	}
}

func TestProjectActivityJobFields(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 7, 31, 12, 0, 0, 0, time.FixedZone("offset", 2*60*60))
	ended := started.Add(time.Minute)
	exit := 1
	rec := &jobstore.JobRecord{
		JobID:          "job_1",
		OwnerSessionID: "child",
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusFailed,
		Reason:         "exit_status",
		Description:    "run tests",
		Command:        "go test ./...",
		Background:     true,
		StartedAt:      started,
		EndedAt:        &ended,
		ExitCode:       &exit,
		OutputBytes:    123,
		OutputPath:     "/tmp/out.log",
	}
	got := ActivityJob(rec, "local:child")
	if got.JobID != "job_1" || got.OwnerSessionID != "child" || got.OwnerRef != "local:child" {
		t.Errorf("identity/owner fields: %+v", got)
	}
	if got.Type != "shell" || got.Status != "failed" || !got.Terminal || got.Outcome != "failure" {
		t.Errorf("lifecycle fields: %+v", got)
	}
	if got.Description != "run tests" || got.Command != "go test ./..." || got.Reason != "exit_status" {
		t.Errorf("description fields: %+v", got)
	}
	if !got.Background || !got.HasOutput || got.OutputBytes != 123 || got.ExitCode == nil || *got.ExitCode != 1 {
		t.Errorf("runtime fields: %+v", got)
	}
	if got.StartedAt != started.UTC().Format(time.RFC3339) || got.EndedAt != ended.UTC().Format(time.RFC3339) {
		t.Errorf("timestamps: %+v", got)
	}
}

func TestProjectActivityJob_NilRecord(t *testing.T) {
	t.Parallel()
	job := ActivityJob(nil, "local:root")
	if job.JobID != "" {
		t.Fatalf("nil record job = %+v, want zero", job)
	}
}

func TestProjectActivityJob_DescriptionFallback(t *testing.T) {
	t.Parallel()
	// Description falls back to Command, then Task.
	exit := 1
	rec := &jobstore.JobRecord{
		JobID: "j1", Type: jobstore.JobShell, OwnerSessionID: "root",
		Status: jobstore.StatusCompleted, Command: "make test",
		StartedAt: time.Unix(100, 0).UTC(), ExitCode: &exit,
	}
	job := ActivityJob(rec, "local:root")
	if job.Description != "make test" {
		t.Fatalf("description = %q, want command fallback", job.Description)
	}
	if job.ExitCode == nil || *job.ExitCode != 1 {
		t.Fatalf("exit code = %v", job.ExitCode)
	}
	// Task fallback when no description or command.
	rec2 := &jobstore.JobRecord{JobID: "j2", Task: "build", StartedAt: time.Unix(100, 0).UTC()}
	job2 := ActivityJob(rec2, "local:root")
	if job2.Description != "build" {
		t.Fatalf("description = %q, want task fallback", job2.Description)
	}
}

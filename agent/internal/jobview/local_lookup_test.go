package jobview

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

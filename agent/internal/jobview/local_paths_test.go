package jobview

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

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

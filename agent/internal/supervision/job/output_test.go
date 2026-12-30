package job

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

const owner = "02wMz5TxvEMoJEDTDGOTil"

func openJobStore(t *testing.T) (string, *jobstore.Store) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.OpenNoSync(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return dir, store
}

// FullOutput reads everything a job wrote, reports an empty store as empty,
// and reports a store whose backing file is gone as an error.
func TestFullOutputReadsEmptyAndUnreadableStores(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "output.log")

	empty, err := jobstore.CreateOutputNoSync(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if got, total, truncated, err := FullOutput(empty); err != nil || got != "" || total != 0 || truncated {
		t.Fatalf("empty FullOutput = %q/%d/%v/%v, want empty", got, total, truncated, err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}

	gonePath := filepath.Join(t.TempDir(), "removed.log")
	gone, err := jobstore.CreateOutputNoSync(gonePath, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.Close(); err != nil {
		t.Fatal(err)
	}
	if err := jobstore.RemoveOutputArtifacts(gonePath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := FullOutput(gone); err == nil {
		t.Fatal("FullOutput on a removed store succeeded")
	}
}

// TestCovStringOutputResult covers StringOutputResult.
func TestCovStringOutputResult(t *testing.T) {
	t.Parallel()
	// With error.
	wantErr := errors.New("read error")
	out, total, truncated, err := StringOutputResult(nil, 100, true, wantErr)
	if !errors.Is(err, wantErr) || out != "" || total != 100 || !truncated {
		t.Fatalf("error result = (%q, %d, %v, %v)", out, total, truncated, err)
	}

	// Without error.
	got, total, truncated, err := StringOutputResult([]byte("hello"), 5, false, nil)
	if err != nil || got != "hello" || total != 5 || truncated {
		t.Fatalf("got=%q total=%d truncated=%v err=%v", got, total, truncated, err)
	}
}

func TestCreateJobOutputRetriesWithoutOverwritingCollision(t *testing.T) {
	dir, store := openJobStore(t)
	first := "job_" + owner + "_000000000000"
	second := "job_" + owner + "_000000000001"
	occupied := filepath.Join(dir, "jobs", first+".log")
	if err := os.WriteFile(occupied, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ids := []string{first, second}
	nextID := func(string) (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}
	jobID, _, output, err := CreateOutput(store, dir, owner, 1024, nextID, jobstore.CreateOutputNoSync)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if jobID != second {
		t.Fatalf("job id = %q, want %q", jobID, second)
	}
	if got, _ := os.ReadFile(occupied); string(got) != "keep me\n" {
		t.Fatalf("occupied artifact changed: %q", got)
	}
}

func TestCreateJobOutputRetriesDurableRecordCollision(t *testing.T) {
	t.Parallel()
	dir, store := openJobStore(t)
	first := "job_" + owner + "_000000000000"
	second := "job_" + owner + "_000000000001"
	startedAt := time.Now()
	if err := store.Append(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             startedAt,
		JobID:          first,
		Type:           jobstore.JobShell,
		OwnerSessionID: owner,
		StartedAt:      &startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	ids := []string{first, second}
	nextID := func(string) (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}

	jobID, _, output, err := CreateOutput(store, dir, owner, 1024, nextID, jobstore.CreateOutputNoSync)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if jobID != second {
		t.Fatalf("job id = %q, want %q", jobID, second)
	}
}

func TestCreateJobOutputExhaustsExactlyEightCollisions(t *testing.T) {
	t.Parallel()
	dir, store := openJobStore(t)
	jobID := "job_" + owner + "_000000000000"
	generationCalls := 0
	creationCalls := 0
	nextID := func(string) (string, error) {
		generationCalls++
		return jobID, nil
	}
	create := func(string, int64) (*jobstore.OutputStore, error) {
		creationCalls++
		return nil, &os.PathError{Op: "open", Path: "occupied", Err: os.ErrExist}
	}

	gotID, gotPath, output, err := CreateOutput(store, dir, owner, 1024, nextID, create)
	if gotID != "" || gotPath != "" || output != nil {
		t.Fatalf("createJobOutput = (%q, %q, %v, %v), want empty allocation", gotID, gotPath, output, err)
	}
	if !errors.Is(err, errJobIDAllocationExhausted) {
		t.Fatalf("createJobOutput error = %v, want %v", err, errJobIDAllocationExhausted)
	}
	if generationCalls != 8 || creationCalls != 8 {
		t.Fatalf("allocation attempts = generation:%d creation:%d, want 8/8", generationCalls, creationCalls)
	}
}

func TestCreateJobOutputRandomSourceFailureReturnsImmediately(t *testing.T) {
	t.Parallel()
	dir, store := openJobStore(t)
	want := errors.New("random source failed")
	generationCalls := 0
	nextID := func(string) (string, error) {
		generationCalls++
		return "", want
	}
	create := func(string, int64) (*jobstore.OutputStore, error) {
		t.Fatal("random source failure reached output creation")
		return nil, nil
	}

	_, _, output, err := CreateOutput(store, dir, owner, 1024, nextID, create)
	if output != nil || !errors.Is(err, want) {
		t.Fatalf("createJobOutput = (%v, %v), want nil/%v", output, err, want)
	}
	if generationCalls != 1 {
		t.Fatalf("job ID generation calls = %d, want 1", generationCalls)
	}
}

func TestCreateJobOutputOrdinaryCreationFailureReturnsImmediately(t *testing.T) {
	t.Parallel()
	dir, store := openJobStore(t)
	jobID := "job_" + owner + "_000000000000"
	want := errors.New("output filesystem failed")
	generationCalls := 0
	creationCalls := 0
	nextID := func(string) (string, error) {
		generationCalls++
		return jobID, nil
	}
	create := func(string, int64) (*jobstore.OutputStore, error) {
		creationCalls++
		return nil, want
	}

	_, _, output, err := CreateOutput(store, dir, owner, 1024, nextID, create)
	if output != nil || !errors.Is(err, want) {
		t.Fatalf("createJobOutput = (%v, %v), want nil/%v", output, err, want)
	}
	if generationCalls != 1 || creationCalls != 1 {
		t.Fatalf("allocation attempts = generation:%d creation:%d, want 1/1", generationCalls, creationCalls)
	}
}

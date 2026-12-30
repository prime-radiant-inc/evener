package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
)

func s1cov_writeJobLog(t *testing.T, stateDir, sessID string, events ...jobstore.Event) string {
	t.Helper()
	dir := jobsDir(stateDir, sessID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("open jobstore: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatalf("append %s: %v", event.Kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close jobstore: %v", err)
	}
	return path
}

func s1cov_corruptJobLog(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open for corrupt: %v", err)
	}
	if _, err := f.WriteString("{not valid json\n"); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// activityJobListFromEvents folds a journal of events through the cached fold
// a page reads, so a projection test hands projection the list shape
// production builds instead of a hand-made one.
func activityJobListFromEvents(t *testing.T, events ...jobstore.Event) *jobview.List {
	t.Helper()
	jobsPath := s1cov_writeJobLog(t, t.TempDir(), "list-fixture", events...)
	list, _, _, err := historicalJobFoldCache.Load(context.Background(), jobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("fold fixture journal: %v", err)
	}
	return list
}

// activityJobListLen returns how many records a list projects across every
// session, shell and unsupported alike.
func activityJobListLen(list *jobview.List) int {
	counts := list.Counts("")
	return counts.Shell + counts.Unsupported
}

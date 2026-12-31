// Package jobtest writes job fixtures shared by stored readers and live session tests.
package jobtest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

const (
	CurrentProject = "current-0000000001"
	SiblingProject = "sibling-0000000002"
	OwnerSessionID = "02wMz5TxvEMoJEDTDGOTil"
)

func Bucket(t *testing.T, stateHome, projectID string) string {
	t.Helper()
	bucket := filepath.Join(stateHome, "evener", "projects", projectID)
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatalf("create project bucket: %v", err)
	}
	return bucket
}

func Seed(t *testing.T, stateDir, ownerSessionID, jobID, outputPath, output string, terminal bool) {
	t.Helper()
	SeedRecord(t, stateDir, ownerSessionID, jobID, outputPath, output, max(1, int64(len(output))), terminal, int64(len(output)), nil)
}

func SeedRecord(t *testing.T, stateDir, ownerSessionID, jobID, outputPath, output string, retentionBytes int64, terminal bool, terminalOutputBytes int64, structuredResult map[string]any) {
	t.Helper()
	derivedOutputPath := filepath.Join(schema.SessionWorkDir(stateDir, ownerSessionID), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(derivedOutputPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	outputStore, err := jobstore.OpenOutputNoSync(derivedOutputPath, retentionBytes)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	if _, err := outputStore.Append([]byte(output)); err != nil {
		_ = outputStore.Close()
		t.Fatalf("append output: %v", err)
	}
	if err := outputStore.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}

	store, err := jobstore.OpenNoSync(filepath.Join(schema.SessionWorkDir(stateDir, ownerSessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open event store: %v", err)
	}
	started := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	startedEvent := jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		OwnerSessionID:   ownerSessionID,
		VisibleToSession: ownerSessionID,
		StartedAt:        &started,
		OutputPath:       outputPath,
		Command:          "printf marker",
	}
	if err := store.Append(startedEvent); err != nil {
		_ = store.Close()
		t.Fatalf("append job start: %v", err)
	}
	if terminal {
		ended := started.Add(time.Second)
		valid := structuredResult != nil
		if err := store.Append(jobstore.Event{
			Kind:                  jobstore.EventJobFinished,
			TS:                    ended,
			JobID:                 jobID,
			Status:                jobstore.StatusCompleted,
			Reason:                "exit_zero",
			EndedAt:               &ended,
			OutputBytes:           terminalOutputBytes,
			TerminalGen:           identifier.MustNewTerminalGeneration(),
			StructuredResult:      structuredResult,
			StructuredResultValid: &valid,
		}); err != nil {
			_ = store.Close()
			t.Fatalf("append job finish: %v", err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close event store: %v", err)
	}
}

package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
)

func TestDelegateRestoreOperationalIOError(t *testing.T) {
	t.Parallel()
	// Nil and ErrNotExist are not operational errors.
	if delegateRestoreOperationalIOError(nil) {
		t.Error("nil should not be operational")
	}
	if delegateRestoreOperationalIOError(os.ErrNotExist) {
		t.Error("ErrNotExist should not be operational")
	}
	// PathError is operational.
	if !delegateRestoreOperationalIOError(&os.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}) {
		t.Error("PathError should be operational")
	}
	// SyscallError is operational.
	if !delegateRestoreOperationalIOError(&os.SyscallError{Syscall: "open", Err: syscall.EIO}) {
		t.Error("SyscallError should be operational")
	}
	// Raw errno is operational.
	if !delegateRestoreOperationalIOError(syscall.EIO) {
		t.Error("Errno should be operational")
	}
	// Generic error is not operational.
	if delegateRestoreOperationalIOError(errors.New("generic")) {
		t.Error("generic error should not be operational")
	}
}

func TestMissingDelegateRestoreInputReason(t *testing.T) {
	t.Parallel()
	stat := os.Stat
	readFile := os.ReadFile

	// Missing resume metadata (empty child session ID).
	reason, err := missingDelegateRestoreInputReason("/tmp", delegatestore.Descriptor{}, stat, readFile)
	if err != nil || reason != notResumableMissingDelegateResumeMetadata {
		t.Fatalf("empty descriptor: reason=%q err=%v", reason, err)
	}

	// Malformed transcript ref (childID mismatch).
	desc := delegatestore.Descriptor{
		ChildSessionID:    "child",
		Task:              "task",
		AgentType:         "general",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		TranscriptRef:     "local:other",
	}
	reason, err = missingDelegateRestoreInputReason("/tmp", desc, stat, readFile)
	if err != nil || reason != notResumableParentLinkageUnavailable {
		t.Fatalf("mismatched ref: reason=%q err=%v", reason, err)
	}

	// Empty stateDir -> missing child session meta.
	desc.TranscriptRef = "local:child"
	reason, err = missingDelegateRestoreInputReason("", desc, stat, readFile)
	if err != nil || reason != notResumableMissingChildSessionMeta {
		t.Fatalf("empty stateDir: reason=%q err=%v", reason, err)
	}

	// WorkingDir missing -> working_dir_missing.
	tmpDir := t.TempDir()
	missingDir := filepath.Join(tmpDir, "nonexistent")
	desc.WorkingDir = missingDir
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableWorkingDirMissing {
		t.Fatalf("missing working dir: reason=%q err=%v", reason, err)
	}

	// WorkingDir stat error (non-ErrNotExist) -> operational error.
	desc.WorkingDir = missingDir
	errStat := func(string) (os.FileInfo, error) { return nil, syscall.EIO }
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, errStat, readFile)
	if err == nil {
		t.Fatalf("stat error should propagate: reason=%q", reason)
	}

	// Missing child session meta file.
	desc.WorkingDir = ""
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableMissingChildSessionMeta {
		t.Fatalf("missing meta file: reason=%q err=%v", reason, err)
	}

	// Corrupt child session meta (invalid JSON).
	childID := "02" + strings.Repeat("a", 20)
	metaPath := schema.SessionMetaPath(tmpDir, childID)
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	desc.ChildSessionID = childID
	desc.TranscriptRef = bucketref.RefFor("", childID)
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableCorruptChildSessionMeta {
		t.Fatalf("corrupt meta: reason=%q err=%v", reason, err)
	}

	// Meta with wrong ID.
	validMeta, _ := json.Marshal(schema.SessionMeta{ID: "wrong"})
	if err := os.WriteFile(metaPath, validMeta, 0o644); err != nil {
		t.Fatal(err)
	}
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableCorruptChildSessionMeta {
		t.Fatalf("wrong ID meta: reason=%q err=%v", reason, err)
	}

	// Valid meta but missing transcript -> missing child transcript.
	correctMeta, _ := json.Marshal(schema.SessionMeta{ID: childID})
	if err := os.WriteFile(metaPath, correctMeta, 0o644); err != nil {
		t.Fatal(err)
	}
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableMissingChildTranscript {
		t.Fatalf("missing transcript: reason=%q err=%v", reason, err)
	}
}

func TestCovDelegateRestoreStat(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Non-existent file — error.
	_, err := s.delegateRestoreStat(t.TempDir() + "/nonexistent")
	if err == nil {
		t.Fatal("non-existent file should return error")
	}
}

func TestCovDelegateRestoreReadFile(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Non-existent file — error.
	_, err := s.delegateRestoreReadFile(t.TempDir() + "/nonexistent")
	if err == nil {
		t.Fatal("non-existent file should return error")
	}
}

func TestCovResolveStableSharedTaskStore(t *testing.T) {
	t.Parallel()
	// nil session — error.
	_, err := (*Session)(nil).resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil session should return error")
	}

	// nil controller — error.
	s := &Session{}
	_, err = s.resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil controller should return error")
	}

	// Empty ownerSessionID — error.
	s.delegateController = &delegateTreeController{}
	_, err = s.resolveStableSharedTaskStore("")
	if err == nil {
		t.Fatal("empty owner should return error")
	}
	_, err = s.resolveStableSharedTaskStore("  ")
	if err == nil {
		t.Fatal("whitespace owner should return error")
	}

	// Controller with no matching owner — error.
	_, err = s.resolveStableSharedTaskStore("owner_nonexistent")
	if err == nil || !strings.Contains(err.Error(), "not resident") {
		t.Fatalf("non-existent owner: %v", err)
	}
}

// TestRuntimeForDelegateOwner_NilController covers the nil-controller guard
// in runtimeForDelegateOwnerLocked.
func TestRuntimeForDelegateOwner_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if got := c.runtimeForDelegateOwnerLocked(delegateSnapshot{}); got != nil {
		t.Fatal("expected nil for nil controller")
	}
}

//go:build unix

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

func TestDelegateReadOnly_TornTailIsReportedButNotRepaired(t *testing.T) {
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	path := seedStableReadonlyTornJournal(t, stateDir, sessionID)
	want := mustReadonlyFileState(t, path)

	tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, sessionID, appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("LoadSessionJobActivityTree torn tail: %v", err)
	}
	diagnostics := stableReadonlyRootDiagnostics(t, tree)
	if !strings.Contains(strings.Join(diagnostics, "\n"), "delegate_journal_torn_tail") {
		t.Fatalf("torn-tail diagnostics = %#v", diagnostics)
	}
	if got := mustReadonlyFileState(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("torn-tail read repaired or mutated journal:\n got=%#v\nwant=%#v", got, want)
	}
}

func TestDelegateReadOnly_FileBytesAndMetadataRemainUnchanged(t *testing.T) {
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	path := seedStableReadonlyTornJournal(t, stateDir, sessionID)
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	fixed := time.Unix(12345, 0).UTC()
	if err := os.Chtimes(path, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	want := mustReadonlyFileState(t, path)

	if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, sessionID, appwire.JobsListParams{}); err != nil {
		t.Fatalf("LoadSessionJobActivityTree: %v", err)
	}
	if got := mustReadonlyFileState(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("read-only projection changed bytes or metadata:\n got=%#v\nwant=%#v", got, want)
	}
}

func TestDelegateReadOnly_NoSessionProviderOrWritableOpen(t *testing.T) {
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	path := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	startedAt := time.Unix(100, 0).UTC()
	if err := store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, JobID: "job_readonly", Type: jobstore.JobShell,
		OwnerSessionID: sessionID, StartedAt: &startedAt,
	}); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	outputPath := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs", "job_readonly.log")
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputPath, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	outputBefore := mustReadonlyFileState(t, outputPath)

	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	fixed := time.Unix(12345, 0).UTC()
	if err := os.Chtimes(path, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	want := mustReadonlyFileState(t, path)

	if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, sessionID, appwire.JobsListParams{}); err != nil {
		t.Fatalf("historical activity projection constructed writable state: %v", err)
	}
	if _, found, err := LoadSessionJobOutputPage(stateDir, sessionID, "job_readonly", nil, 1, nil); err != nil || !found {
		t.Fatalf("historical output-page projection: found=%v err=%v", found, err)
	}
	if got := mustReadonlyFileState(t, outputPath); !reflect.DeepEqual(got, outputBefore) {
		t.Fatalf("historical reads changed output bytes or metadata:\n got=%#v\nwant=%#v", got, outputBefore)
	}
	if got := mustReadonlyFileState(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("historical reads changed journal bytes or metadata:\n got=%#v\nwant=%#v", got, want)
	}
}

type stableReadonlyFileState struct {
	Inode uint64
	Size  int64
	Mode  os.FileMode
	Mtime time.Time
	Bytes []byte
	Hash  [sha256.Size]byte
}

func mustReadonlyFileState(t *testing.T, path string) stableReadonlyFileState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("file info for %s has %T system data", path, info.Sys())
	}
	return stableReadonlyFileState{
		Inode: stat.Ino,
		Size:  info.Size(),
		Mode:  info.Mode(),
		Mtime: info.ModTime(),
		Bytes: bytes.Clone(raw),
		Hash:  sha256.Sum256(raw),
	}
}

func TestDelegateControllerCloseDrainRetriesStaleEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerRunning(t, c, "dlg_unrelated", "")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	stop := c.stopForResult(result)
	transcriptPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := syscall.Mkfifo(transcriptPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	nextTranscriptPath := transcriptPath + ".next"
	if err := syscall.Mkfifo(nextTranscriptPath, 0o600); err != nil {
		t.Fatalf("Mkfifo next pass: %v", err)
	}
	readerOpened := make(chan struct{}, 2)
	releaseFirst := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		for pass := range 2 {
			file, openErr := os.OpenFile(transcriptPath, os.O_WRONLY, 0)
			if openErr != nil {
				writerDone <- openErr
				return
			}
			readerOpened <- struct{}{}
			if pass == 0 {
				<-releaseFirst
				if renameErr := os.Rename(nextTranscriptPath, transcriptPath); renameErr != nil {
					writerDone <- renameErr
					return
				}
			}
			_, writeErr := file.WriteString(`{"kind":"header","format_version":2,"session_id":"child-dlg_target","created_at":"0001-01-01T00:00:00Z","profile_id":"","model":""}` + "\n")
			closeErr := file.Close()
			if writeErr != nil || closeErr != nil {
				writerDone <- errors.Join(writeErr, closeErr)
				return
			}
		}
		writerDone <- nil
	}()

	drainResult := make(chan error, 1)
	go func() { drainResult <- c.drainStopForClose(context.Background(), stop) }()
	<-readerOpened
	if _, err := c.BeginShellWork(delegateLease{delegateID: "dlg_unrelated", generation: 1}); err != nil {
		t.Fatalf("BeginShellWork unrelated evidence mutation: %v", err)
	}
	close(releaseFirst)
	if err := <-drainResult; err != nil {
		var writerErr error
		select {
		case writerErr = <-writerDone:
		default:
			// Release the second FIFO writer on the old early-return path.
			reader, openErr := os.Open(transcriptPath)
			if openErr == nil {
				_ = reader.Close()
			}
			writerErr = <-writerDone
		}
		t.Fatalf("drainStopForClose after stale evidence = %v (writer: %v)", err, writerErr)
	}
	if err := <-writerDone; err != nil {
		t.Fatalf("transcript FIFO writer: %v", err)
	}
	select {
	case <-stop.done:
	default:
		t.Fatal("stop remained pending after stale evidence recollection")
	}
}

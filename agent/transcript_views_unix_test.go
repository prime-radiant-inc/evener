//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
)

func TestReadDelegateFamilyJournalRefusesAliases(t *testing.T) {
	t.Parallel()
	rootID := identifier.MustNewSessionID()
	target := schema.SessionDelegateJournalPath(t.TempDir(), rootID)
	appendDelegateFamilyTestEvents(t, target, make(delegatestore.State),
		delegateFamilyTestCreated("dlg-child", identifier.MustNewSessionID(), rootID, "fixture"))

	for _, tc := range []struct {
		name   string
		target string
		link   func(string, string) string
	}{
		{"session directory", filepath.Dir(target), schema.SessionWorkDir},
		{"journal", target, schema.SessionDelegateJournalPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			link := tc.link(stateDir, rootID)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			if journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID); err == nil || len(journal.Edges) != 0 {
				t.Fatalf("read through symlink = %+v, %v", journal, err)
			}
		})
	}
}

func TestReadDelegateFamilyJournalRefusesFIFOWithoutWriter(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		done <- err
	}()
	if err := testwait.Receive(t, "journal read on a FIFO without a writer", done); err == nil {
		t.Fatal("accepted a FIFO as a delegate journal")
	}
}

func TestExportATIFAppliesUmaskOnlyToNewFiles(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	dir := t.TempDir()
	src := w3sub_writeATIFTranscript(t, dir)
	out := filepath.Join(dir, "trajectory.json")
	checkExport := func(want os.FileMode) {
		t.Helper()
		if err := exportATIF(src, out, ""); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("export mode = %04o, want %04o", got, want)
		}
	}
	checkExport(0o600)
	if err := os.Chmod(out, 0o664); err != nil {
		t.Fatal(err)
	}
	checkExport(0o664)
}

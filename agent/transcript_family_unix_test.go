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

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// A daemon killed between creating a delegate's transcript and writing its
// header leaves a file without a complete first line. The root session must
// still start.
func TestDelegateAttentionRepairAcceptsTranscriptWithoutHeader(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			const childID = "child"
			path := transcriptPath(stateDir, childID)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			controller := &delegateTreeController{
				stateDir:      stateDir,
				rootSessionID: "root",
				now:           time.Now,
				durable: delegatestore.State{"dlg": {
					Phase:      delegatestore.PhaseClosed,
					Descriptor: delegatestore.Descriptor{ChildSessionID: childID, TranscriptRef: encodeRef("", childID)},
				}},
			}
			if err := repairPermanentlyUnreachableDelegateAttention(controller); err != nil {
				t.Fatalf("a delegate that recorded nothing stops its root session: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// The start reads the transcript of every delegate, closes the one that never
// recorded anything and repairs what the closing fences off. It succeeds, and
// so does every later one. The delegate beside it stays usable.
func TestSessionStartsBesideADelegateThatRecordedNothing(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
			seedStableAttentionRepairDelegate(t, c, "dlg_blank", "", true)
			seedStableAttentionRepairDelegate(t, c, "dlg_sound", "", true)
			path := transcriptPath(c.stateDir, "child-dlg_blank")
			writeEmptyAttentionTranscript(t, transcriptPath(c.stateDir, "root-session"), "root-session")
			writeEmptyAttentionTranscript(t, transcriptPath(c.stateDir, "child-dlg_sound"), "child-dlg_sound")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			copyDelegateJournalForBootstrap(t, c, journalPath)

			for start := 1; start <= 2; start++ {
				root := newAttentionRepairRoot(c.stateDir, nil)
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatalf("start %d: %v", start, err)
				}
				root.delegateController.mu.Lock()
				blank, sound := *root.delegateController.durable["dlg_blank"], *root.delegateController.durable["dlg_sound"]
				root.delegateController.mu.Unlock()
				if blank.Phase != delegatestore.PhaseClosed || blank.Resumable {
					t.Errorf("start %d: the delegate that recorded nothing is %q, resumable %t", start, blank.Phase, blank.Resumable)
				}
				if sound.Phase != delegatestore.PhaseIdle || !sound.Resumable {
					t.Errorf("start %d: the delegate beside it is %q, resumable %t", start, sound.Phase, sound.Resumable)
				}
				if err := root.closeOwnedDelegateStore(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// A damaged first line with records behind it is another matter: what the
// delegate is owed is unknown, so the start sets it aside and closes nothing.
func TestSessionSetsAsideADelegateRecordItCannotRead(t *testing.T) {
	t.Parallel()
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg", "", true)
	path := transcriptPath(c.stateDir, "child-dlg")
	writeDelegateAttentionTranscript(t, path, "child-dlg", "delegate:owed")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, records, _ := strings.Cut(string(whole), "\n")
	if records == "" {
		t.Fatal("the transcript holds no record behind its header")
	}
	damaged := `{"type":"hea` + "\n" + records
	if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}
	writeEmptyAttentionTranscript(t, transcriptPath(c.stateDir, "root-session"), "root-session")
	copyDelegateJournalForBootstrap(t, c, journalPath)

	root := newAttentionRepairRoot(c.stateDir, nil)
	if err := root.bootstrapDelegateResources(); err != nil {
		t.Fatal(err)
	}
	if !root.delegateController.storageUnavailable("dlg") {
		t.Error("the start did not set the delegate aside")
	}
	root.delegateController.mu.Lock()
	delegate := *root.delegateController.durable["dlg"]
	root.delegateController.mu.Unlock()
	if delegate.Phase != delegatestore.PhaseIdle || !delegate.Resumable {
		t.Errorf("the delegate is %q, resumable %t", delegate.Phase, delegate.Resumable)
	}
	if err := root.closeOwnedDelegateStore(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != damaged {
		t.Errorf("the delegate's transcript changed: %q, %v", got, err)
	}
}

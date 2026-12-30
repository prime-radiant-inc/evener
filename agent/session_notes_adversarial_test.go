package agent

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

// notesRenameFailureFS fails only the mutation's metadata rename. All reads,
// temp writes, the concurrent autosave rename, and reload use the real disk.
// before, when set, runs ahead of every rename decision: the save holds no
// session lock there, so a test can stage what a concurrent publication does
// in that window.
type notesRenameFailureFS struct {
	afero.Fs
	fail   bool
	err    error
	before func()
}

func (fs *notesRenameFailureFS) Rename(old, newPath string) error {
	if fs.before != nil {
		fs.before()
	}
	if fs.fail {
		return fs.err
	}
	return fs.Fs.Rename(old, newPath)
}

func TestNotesMetadataFailureCannotEscapeAutosave(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"agent-note", "url-add", "url-remove", "url-rpc-remove"} {
		t.Run(operation, func(t *testing.T) {
			s := newNotesToolSession(t)
			s.stateDir = t.TempDir()
			s.setAgentNote("committed note")
			entry, err := s.addSessionURL("https://example.com/committed", "committed label")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.ensureClientMutationStore(); err != nil {
				t.Fatal(err)
			}
			if err := s.autoSaveMeta(); err != nil {
				t.Fatal(err)
			}
			before, err := schema.LoadSessionMeta(s.stateDir, s.id)
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("metadata rename rejected")
			fs := &notesRenameFailureFS{Fs: afero.NewOsFs(), err: failure}
			s.cfg.testOnly.metaFS = fs

			var mutate func() error
			var frame string
			switch operation {
			case "agent-note":
				frame = "mutateAgentNoteSerialized"
				mutate = func() error {
					_, _, _, _, err := s.mutateAgentNoteSerialized("rejected note")
					return err
				}
			case "url-add":
				frame = "mutateSessionURLAddSerialized"
				mutate = func() error {
					_, _, err := s.mutateSessionURLAddSerialized("https://example.com/rejected", "rejected label")
					return err
				}
			case "url-remove":
				frame = "mutateSessionURLRemoveSerialized"
				mutate = func() error {
					_, _, err := s.mutateSessionURLRemoveSerialized(entry.ID)
					return err
				}
			case "url-rpc-remove":
				frame = "RemoveSessionURL"
				mutate = func() error {
					_, err := s.RemoveSessionURL("rejected-removal", entry.ID)
					return err
				}
			}

			// Own the real autosave serializer BEFORE its snapshot, then park
			// the mutation on that mutex. Waiting for tentative state instead
			// would deadlock the corrected code, which mutates only AFTER locking.
			s.metaSaveMu.Lock()
			unlock := releaseOnce(s.metaSaveMu.Unlock)
			defer unlock()
			mutationDone := make(chan error, 1)
			go func() { mutationDone <- mutate() }()
			deadline := time.Now().Add(5 * time.Second) // tripwire, not scheduling
			for {
				parked := false
				for g := range strings.SplitSeq(goroutineDump(), "\n\ngoroutine ") {
					if !strings.Contains(g, "created by primeradiant.com/evener/agent.TestNotesMetadataFailureCannotEscapeAutosave.") {
						continue
					}
					lines := strings.Split(g, "\n")
					for i, line := range lines {
						// The caller right after the lock wrapper distinguishes
						// metaSaveMu from a nested s.mu wait while reading or
						// mutating the store. The wrapper's own frame sits between.
						if !strings.HasPrefix(line, "sync.(*Mutex).Lock(") {
							continue
						}
						caller := i + 2
						for caller < len(lines) && strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent.(*tracedMutex).") {
							caller += 2
						}
						if caller < len(lines) && strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent.(*Session)."+frame+"(") {
							parked = true
							break
						}
					}
					if parked {
						break
					}
				}
				if parked {
					break
				}
				if time.Now().After(deadline) {
					unlock()
					<-mutationDone
					t.Fatalf("mutation did not park on autosave serializer:\n%s", goroutineDump())
				}
				runtime.Gosched()
			}
			// This is the real autosave snapshot+write path with its required
			// lock held. Old code exposes tentative state here, before its own
			// save can fail. Corrected code still exposes committed state.
			autosaveErr := s.autoSaveMetaLocked()
			fs.fail = true
			unlock()
			mutationErr := <-mutationDone
			fs.fail = false
			if autosaveErr != nil {
				t.Fatalf("concurrent autosave: %v", autosaveErr)
			}
			if !errors.Is(mutationErr, failure) {
				t.Fatalf("mutation error = %v, want Rename failure", mutationErr)
			}
			_, liveNote, liveURLs := s.notesSnapshotAll()
			if liveNote != before.AgentNote || !reflect.DeepEqual(liveURLs, before.SessionURLs) {
				t.Fatalf("live rollback: note %q, URLs %+v; want note %q, URLs %+v", liveNote, liveURLs, before.AgentNote, before.SessionURLs)
			}
			for {
				select {
				case ev := <-s.Events():
					if ev.Kind == events.EventNotesUpdated || ev.Kind == events.EventUrlsUpdated {
						t.Errorf("rejected mutation emitted success: %+v", ev)
					}
				default:
					goto drained
				}
			}
		drained:
			reloaded, err := schema.LoadSessionMeta(s.stateDir, s.id)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.AgentNote != before.AgentNote || !reflect.DeepEqual(reloaded.SessionURLs, before.SessionURLs) {
				t.Fatalf("rejected mutation escaped autosave: disk note %q, URLs %+v; rolled-back note %q, URLs %+v", reloaded.AgentNote, reloaded.SessionURLs, liveNote, liveURLs)
			}
		})
	}
}

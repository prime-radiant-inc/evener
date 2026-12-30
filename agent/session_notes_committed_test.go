package agent

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

var errParkedNotesSave = errors.New("injected meta save failure")

func newCommittedNotesSession(t *testing.T) *Session {
	t.Helper()
	s := newNotesToolSession(t)
	s.stateDir = t.TempDir()
	if _, err := s.SetHumanNote("seed-human", "committed human note"); err != nil {
		t.Fatal(err)
	}
	return s
}

// notesCut is one reader-visible notes tuple.
type notesCut struct {
	human string
	agent string
	urls  []schema.SessionURL
}

// notesProjectionCut is the full four-field tuple notesProjectionSnapshot
// returns: the cut readers of the projection (Meta, notes_read, the context
// block) consume.
type notesProjectionCut struct {
	human         string
	agent         string
	urls          []schema.SessionURL
	everProjected bool
}

func (c notesProjectionCut) String() string {
	return fmt.Sprintf("{human: %q, agent: %q, urls: %s, everProjected: %t}",
		c.human, c.agent, formatNotesCutURLs(c.urls), c.everProjected)
}

// readNotesProjectionCut takes one notesProjectionSnapshot cut.
func readNotesProjectionCut(s *Session) notesProjectionCut {
	human, agent, urls, everProjected := s.notesProjectionSnapshot()
	return notesProjectionCut{
		human:         human,
		agent:         agent,
		urls:          append([]schema.SessionURL(nil), urls...),
		everProjected: everProjected,
	}
}

func formatNotesCutURLs(urls []schema.SessionURL) string {
	parts := make([]string, 0, len(urls))
	for _, u := range urls {
		parts = append(parts, u.URL)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// parkNotesSave stops the writer at its durability point. Release also runs
// during cleanup so a failed read cannot strand the writer.
func parkNotesSave(t *testing.T, fault *func() error, mutate func() error) func(error) error {
	t.Helper()
	entered := make(chan struct{})
	releaseCh := make(chan struct{})
	var faultErr error
	var signaled sync.Once
	*fault = func() error {
		signaled.Do(func() { close(entered) })
		<-releaseCh
		return faultErr
	}
	done := make(chan error, 1)
	go func() { done <- mutate() }()
	var (
		releaseOnce sync.Once
		releaseErr  error
	)
	release := func(err error) error {
		releaseOnce.Do(func() {
			faultErr = err
			close(releaseCh)
			releaseErr = <-done
			*fault = nil
		})
		return releaseErr
	}
	t.Cleanup(func() { release(errParkedNotesSave) })
	testwait.Receive(t, "notes mutation at its persistence boundary", entered)
	return release
}

func readNotesReaders(t *testing.T, s *Session) (meta, snapshot notesCut, toolOutput string) {
	t.Helper()
	metaState := s.Meta()
	human, agent, urls := s.notesSnapshotAll()
	meta = notesCut{
		human: metaState.HumanNote,
		agent: metaState.AgentNote,
		urls:  append([]schema.SessionURL(nil), metaState.SessionURLs...),
	}
	snapshot = notesCut{
		human: human,
		agent: agent,
		urls:  append([]schema.SessionURL(nil), urls...),
	}
	toolOutput = notesToolExec(t.Context(), t, s, "notes-read-committed", "notes_read", map[string]any{})
	return meta, snapshot, toolOutput
}

// assertNotesCutCommitted fails when a reader surface reports anything other
// than want, naming the field that exposed an uncommitted value.
func assertNotesCutCommitted(t *testing.T, surface string, got, want notesCut) {
	t.Helper()
	if got.human != want.human {
		t.Errorf("%s human note = %q while a notes save was parked or had failed; want the committed %q", surface, got.human, want.human)
	}
	if got.agent != want.agent {
		t.Errorf("%s agent note = %q while a notes save was parked or had failed; want the committed %q (a tentative value reached readers before its save landed)", surface, got.agent, want.agent)
	}
	if !reflect.DeepEqual(got.urls, want.urls) {
		t.Errorf("%s URL list = %s while a notes save was parked or had failed; want the committed %s (a tentative list reached readers before its save landed)", surface, formatNotesCutURLs(got.urls), formatNotesCutURLs(want.urls))
	}
}

func assertNotesSaveRejected(t *testing.T, s *Session, mutationErr error, want notesCut) {
	t.Helper()
	if !errors.Is(mutationErr, errParkedNotesSave) {
		t.Errorf("parked mutation error = %v, want the injected save failure", mutationErr)
	}
	if liveNote := s.agentNoteForTest(); liveNote != want.agent {
		t.Errorf("live agent note after rejected save = %q, want rolled back to %q", liveNote, want.agent)
	}
	if liveURLs := s.SessionURLsForTest(); !reflect.DeepEqual(liveURLs, want.urls) {
		t.Errorf("live URL list after rejected save = %s, want rolled back to %s", formatNotesCutURLs(liveURLs), formatNotesCutURLs(want.urls))
	}
	assertNotesRollback(t, s, want)
}

func assertNotesRollback(t *testing.T, s *Session, want notesCut) {
	t.Helper()
	meta, snapshot, _ := readNotesReaders(t, s)
	assertNotesCutCommitted(t, "Meta() after rejected save", meta, want)
	assertNotesCutCommitted(t, "notesSnapshotAll() after rejected save", snapshot, want)
	assertNoNotesUpdates(t, s)
}

func assertNoNotesUpdates(t *testing.T, s *Session) {
	t.Helper()
	for len(s.Events()) > 0 {
		if ev := <-s.Events(); ev.Kind == events.EventNotesUpdated || ev.Kind == events.EventUrlsUpdated {
			t.Errorf("rejected notes save emitted %s: %+v", ev.Kind, ev.Data)
		}
	}
}

func TestReadersSeeOnlyCommittedNotesWhileSaveIsParked(t *testing.T) {
	t.Run("agent-note", func(t *testing.T) {
		s := newCommittedNotesSession(t)
		if _, _, _, _, err := s.mutateAgentNoteSerialized("committed agent note"); err != nil {
			t.Fatal(err)
		}
		drainNotesEvents(s)
		want := notesCut{human: "committed human note", agent: "committed agent note"}
		release := parkNotesSave(t, &s.cfg.testOnly.notesAutoSaveFault, func() error {
			_, _, _, _, err := s.mutateAgentNoteSerialized("tentative agent note")
			return err
		})
		meta, snapshot, toolOutput := readNotesReaders(t, s)
		if strings.Contains(toolOutput, "tentative agent note") {
			t.Errorf("notes_read output carried the tentative agent note while its save was parked:\n%s", toolOutput)
		}
		if !strings.Contains(toolOutput, "committed agent note") {
			t.Errorf("notes_read output dropped the committed agent note while a new value's save was parked:\n%s", toolOutput)
		}
		mutationErr := release(errParkedNotesSave)
		assertNotesCutCommitted(t, "Meta() while the agent-note save was parked", meta, want)
		assertNotesCutCommitted(t, "notesSnapshotAll() while the agent-note save was parked", snapshot, want)
		assertNotesSaveRejected(t, s, mutationErr, want)
	})

	t.Run("url-add", func(t *testing.T) {
		s := newCommittedNotesSession(t)
		committed, _, err := s.mutateSessionURLAddSerialized("https://committed.test/committed", "committed")
		if err != nil {
			t.Fatal(err)
		}
		drainNotesEvents(s)
		want := notesCut{human: "committed human note", urls: []schema.SessionURL{committed}}
		release := parkNotesSave(t, &s.cfg.testOnly.notesAutoSaveFault, func() error {
			_, _, err := s.mutateSessionURLAddSerialized("https://tentative.test/tentative", "tentative")
			return err
		})
		meta, snapshot, toolOutput := readNotesReaders(t, s)
		if strings.Contains(toolOutput, "tentative.test") {
			t.Errorf("notes_read output carried the tentative URL while its save was parked:\n%s", toolOutput)
		}
		if !strings.Contains(toolOutput, "committed.test/committed") {
			t.Errorf("notes_read output dropped the committed URL while a new URL's save was parked:\n%s", toolOutput)
		}
		mutationErr := release(errParkedNotesSave)
		assertNotesCutCommitted(t, "Meta() while the URL-add save was parked", meta, want)
		assertNotesCutCommitted(t, "notesSnapshotAll() while the URL-add save was parked", snapshot, want)
		assertNotesSaveRejected(t, s, mutationErr, want)
	})

	t.Run("url-remove", func(t *testing.T) {
		s := newCommittedNotesSession(t)
		keep, _, err := s.mutateSessionURLAddSerialized("https://committed.test/keep", "keep")
		if err != nil {
			t.Fatal(err)
		}
		doomed, _, err := s.mutateSessionURLAddSerialized("https://committed.test/doomed", "doomed")
		if err != nil {
			t.Fatal(err)
		}
		drainNotesEvents(s)
		want := notesCut{human: "committed human note", urls: []schema.SessionURL{keep, doomed}}
		release := parkNotesSave(t, &s.cfg.testOnly.notesAutoSaveFault, func() error {
			removed, _, err := s.mutateSessionURLRemoveSerialized(doomed.ID)
			if err == nil && !removed {
				return errors.New("parked removal did not remove the entry")
			}
			return err
		})
		meta, snapshot, toolOutput := readNotesReaders(t, s)
		for _, url := range []string{keep.URL, doomed.URL} {
			if !strings.Contains(toolOutput, url) {
				t.Errorf("notes_read output dropped %q while its removal's save was parked:\n%s", url, toolOutput)
			}
		}
		mutationErr := release(errParkedNotesSave)
		assertNotesCutCommitted(t, "Meta() while the URL-remove save was parked", meta, want)
		assertNotesCutCommitted(t, "notesSnapshotAll() while the URL-remove save was parked", snapshot, want)
		assertNotesSaveRejected(t, s, mutationErr, want)
	})

	// The human note commits at the journal's effect-snapshot rename.
	t.Run("human-note", func(t *testing.T) {
		s := newDurableHumanNoteSession(t)
		if _, err := s.SetHumanNote("seed-human", "committed human note"); err != nil {
			t.Fatal(err)
		}
		drainNotesEvents(s)
		want := notesCut{human: "committed human note"}
		release := parkNotesSave(t, &s.clientMutations.Faults.BeforeEffectSnapshotRename, func() error {
			_, err := s.SetHumanNote("tentative-human", "tentative human note")
			return err
		})
		meta, snapshot, toolOutput := readNotesReaders(t, s)
		// Guard against a vacuous pass: the mutation must really be in flight,
		// holding its reservation, or the parked window proves nothing.
		if _, ok := s.clientMutations.Snapshot().Journal["tentative-human"]; !ok {
			t.Fatalf("the parked human-note mutation left no journal record, so the window under test is not real")
		}
		if strings.Contains(toolOutput, "tentative human note") {
			t.Errorf("notes_read output carried the tentative human note while its save was parked:\n%s", toolOutput)
		}
		if !strings.Contains(toolOutput, "committed human note") {
			t.Errorf("notes_read output dropped the committed human note while a new value's save was parked:\n%s", toolOutput)
		}
		mutationErr := release(errParkedNotesSave)
		assertNotesCutCommitted(t, "Meta() while the human-note save was parked", meta, want)
		assertNotesCutCommitted(t, "notesSnapshotAll() while the human-note save was parked", snapshot, want)
		wire, ok := errors.AsType[appwire.WireError](mutationErr)
		data, hasData := appwire.ErrorDataOf(wire.Data)
		if !ok || wire.Code != appwire.CodeInternalError || !hasData || data.MutationOutcome != appwire.MutationOutcomeUnknown || data.ClientMutationID != "tentative-human" {
			t.Errorf("parked human-note mutation error = %+v, want an uncertain save", mutationErr)
		}
		if canonical, _ := s.notesSnapshot(); canonical != want.human {
			t.Errorf("canonical human note after rejected save = %q, want %q", canonical, want.human)
		}
		assertNotesRollback(t, s, want)
	})
}

// runParkedAtomicCut starts with an already-projected notes state, parks mutate in
// its metadata save, and returns the projection cut before the mutation, the
// cut read while the save was parked, and the cut after the save committed.
// It fails the test when the parked cut is not the whole previous tuple: the
// reader must see either all of the old state or all of the new state.
func runParkedAtomicCut(t *testing.T, s *Session, mutate func() error) (previous, parked, advanced notesProjectionCut) {
	t.Helper()
	previous = readNotesProjectionCut(s)
	if !previous.everProjected {
		t.Fatalf("seed did not project notes context; previous cut = %s", previous)
	}
	release := parkNotesSave(t, &s.cfg.testOnly.notesAutoSaveFault, mutate)
	parked = readNotesProjectionCut(s)
	mutationErr := release(nil)
	if mutationErr != nil {
		t.Fatalf("parked save did not commit: %v", mutationErr)
	}
	advanced = readNotesProjectionCut(s)
	if !reflect.DeepEqual(parked, previous) {
		t.Errorf("reader saw a mixed notes cut while a save was parked:\n"+
			"  parked:   %s\n  previous: %s\n"+
			"readers must see the whole previous tuple or the whole new tuple, never a mix "+
			"(here one field advanced while the others had not committed yet)", parked, previous)
	}
	return previous, parked, advanced
}

func TestNotesProjectionSnapshotIsOneAtomicCut(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T) *Session {
		t.Helper()
		s := newCommittedNotesSession(t)
		if _, _, _, _, err := s.mutateAgentNoteSerialized("committed agent note"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.mutateSessionURLAddSerialized("https://committed.test/x", "committed"); err != nil {
			t.Fatal(err)
		}
		// Project once so the seed includes notesEverProjected=true; the
		// projection record and flag are part of the tuple under test.
		s.maybeAppendNotesContext()
		drainNotesEvents(s)
		return s
	}

	t.Run("agent-note", func(t *testing.T) {
		s := seed(t)
		previous, _, advanced := runParkedAtomicCut(t, s, func() error {
			_, _, _, _, err := s.mutateAgentNoteSerialized("tentative agent note")
			return err
		})
		want := previous
		want.agent = "tentative agent note"
		if !reflect.DeepEqual(advanced, want) {
			t.Errorf("notes cut after the agent-note save committed = %s, want the whole new tuple %s", advanced, want)
		}
	})

	t.Run("url-add", func(t *testing.T) {
		s := seed(t)
		previous, _, advanced := runParkedAtomicCut(t, s, func() error {
			_, _, err := s.mutateSessionURLAddSerialized("https://tentative.test/added", "added")
			return err
		})
		if advanced.human != previous.human || advanced.agent != previous.agent || advanced.everProjected != previous.everProjected {
			t.Errorf("notes cut after the URL-add save committed = %s, want human/agent/everProjected unchanged from %s", advanced, previous)
		}
		if len(advanced.urls) != len(previous.urls)+1 {
			t.Fatalf("URL list after commit = %s, want exactly one appended entry on %s", formatNotesCutURLs(advanced.urls), formatNotesCutURLs(previous.urls))
		}
		if !reflect.DeepEqual(advanced.urls[:len(previous.urls)], previous.urls) {
			t.Errorf("URL list after commit = %s, want the previous entries %s unchanged", formatNotesCutURLs(advanced.urls), formatNotesCutURLs(previous.urls))
		}
		if last := advanced.urls[len(advanced.urls)-1]; last.URL != "https://tentative.test/added" || last.Label != "added" {
			t.Errorf("appended URL entry = %+v, want the committed https://tentative.test/added (added)", last)
		}
	})
}

// The ever-projected transition publishes the committed cut, never the live
// staging store: a staged value exists only between a mutator's write and its
// metadata save, and a reader that observed it would keep it even if that save
// failed. The mutators hold notesUpdateMu across that window and this call site
// holds it too, but the property is pinned at the store level so a future caller
// without the lock cannot reintroduce the leak.
func TestNotesProjectionPublishesTheCommittedCutNotTheStagingStore(t *testing.T) {
	t.Parallel()
	s := newCommittedNotesSession(t)
	if _, _, _, _, err := s.mutateAgentNoteSerialized("committed agent note"); err != nil {
		t.Fatal(err)
	}

	// Simulate a mutator that staged a value and has not saved it: this is the
	// state a publish that read the live store would capture.
	s.mu.Lock()
	s.notes.StageAgentNote("tentative agent note")
	s.mu.Unlock()

	s.maybeAppendNotesContext()

	human, agent, _, everProjected := s.notesProjectionSnapshot()
	if agent != "committed agent note" {
		t.Fatalf("published cut captured the staged agent note: %q", agent)
	}
	if human != "committed human note" {
		t.Fatalf("published cut human note = %q, want the committed one", human)
	}
	if !everProjected {
		t.Fatalf("published cut lost the ever-projected transition")
	}
}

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

			// Hold the autosave serializer before its snapshot. The mutation
			// cannot stage tentative state until it acquires this lock.
			s.metaSaveMu.Lock()
			mutationDone := make(chan error, 1)
			go func() { mutationDone <- mutate() }()
			release := sync.OnceValue(func() error {
				s.metaSaveMu.Unlock()
				return <-mutationDone
			})
			defer release()
			testwait.UntilSeen(t, "mutation to park on autosave serializer", func() (bool, string) {
				dump := goroutineDump()
				for g := range strings.SplitSeq(dump, "\n\ngoroutine ") {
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
						for caller < len(lines) && strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent/internal/locktrace.(*Mutex).") {
							caller += 2
						}
						if caller < len(lines) && strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent.(*Session)."+frame+"(") {
							return true, ""
						}
					}
				}
				return false, dump
			})
			// Autosave must write only committed state to disk.
			autosaveErr := s.autoSaveMetaLocked()
			fs.fail = true
			mutationErr := release()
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
			assertNoNotesUpdates(t, s)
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

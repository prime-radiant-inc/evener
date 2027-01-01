package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

var errParkedNotesSave = errors.New("injected meta save failure")

func newCommittedNotesSession(t *testing.T) *Session {
	t.Helper()
	s := newDurableHumanNoteSession(t)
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

func fenceHumanNoteSaves(t *testing.T, s *Session) {
	t.Helper()
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHumanNoteFenceRejectsWholeSave(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("save crossed the interrupt fence")
	}
	human, _ := s.notesSnapshot()
	if human != "" {
		t.Fatalf("refused save changed note to %q", human)
	}
	if n := len(s.clientMutations.Snapshot().SteeringOrder); n != 0 {
		t.Fatalf("refused save queued %d notifications", n)
	}
}

func TestHumanNoteAtomicDurability(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"reservation", "before-effect", "after-effect"} {
		t.Run(boundary, func(t *testing.T) {
			s := newDurableHumanNoteSession(t)
			if _, err := s.SetHumanNote("initial", "old"); err != nil {
				t.Fatal(err)
			}
			fault := func() error { return errors.New("filesystem boundary") }
			switch boundary {
			case "reservation":
				s.clientMutations.Faults.AfterReservation = fault
			case "before-effect":
				s.clientMutations.Faults.BeforeEffectSnapshotRename = fault
			case "after-effect":
				s.clientMutations.Faults.AfterEffectSnapshotRename = fault
			}
			if _, err := s.SetHumanNote("save", " new\nvalue "); err == nil {
				t.Fatal("fault was not reported")
			}
			disk, err := mutationstore.Load(afero.NewOsFs(), s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			want, count := "old", 1
			if boundary == "after-effect" {
				want, count = "new\nvalue", 2
			}
			if disk.HumanNote == nil || *disk.HumanNote != want || len(disk.SteeringOrder) != count {
				t.Fatalf("disk note/steering = %+v / %v; want %q / %d", disk.HumanNote, disk.SteeringOrder, want, count)
			}
			if live, _ := s.notesSnapshot(); live != want {
				t.Fatalf("live = %q, want %q", live, want)
			}
			if got := s.Meta().HumanNote; got != want {
				t.Fatalf("meta = %q, want %q", got, want)
			}
			reloadHumanNoteStore(t, s)
			response, err := s.SetHumanNote("save", " new\nvalue ")
			if err != nil {
				t.Fatal(err)
			}
			if response.Note != "new\nvalue" || response.Receipt.ClientMutationID != "save" {
				t.Fatalf("response = %+v", response)
			}
			if _, err := s.SetHumanNote("newer", "latest"); err != nil {
				t.Fatal(err)
			}
			replay, err := s.SetHumanNote("save", " new\nvalue ")
			if err != nil {
				t.Fatal(err)
			}
			if replay.Note != "new\nvalue" || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("replay = %+v", replay)
			}
			if live, _ := s.notesSnapshot(); live != "latest" {
				t.Fatalf("retry reverted note: %q", live)
			}
			disk, err = mutationstore.Load(afero.NewOsFs(), s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			if len(disk.SteeringOrder) != 3 || len(disk.Journal) != 3 {
				t.Fatalf("duplicate transaction: %+v", disk.SteeringOrder)
			}
			if disk.Journal["save"].SteeringKind != events.SteeringKindHumanNote {
				t.Fatal("durable human-note kind missing")
			}
		})
	}
}

func TestHumanNoteRecoveryChecksEffectFence(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	s.clientMutations.Faults.AfterReservation = func() error { return errors.New("reservation crash") }
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("missing reservation fault")
	}
	store, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("recovery bypassed effect fence")
	}
	if human, _ := s.notesSnapshot(); human != "" {
		t.Fatalf("refused recovery stored %q", human)
	}
	if len(store.Snapshot().SteeringOrder) != 0 {
		t.Fatal("refused recovery queued notification")
	}
}

func TestHumanNoteRestoreCanonicalFixtures(t *testing.T) {
	t.Parallel()
	for _, note := range []string{"saved-sentinel", ""} {
		t.Run(note, func(t *testing.T) {
			s := newNotesToolSession(t)
			meta := s.Meta()
			meta.HumanNote = "stale-sentinel"
			stateDir := t.TempDir()
			path := mutationstore.FilePath(stateDir, meta.ID)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			data := []byte(fmt.Sprintf(`{"version":1,"session_id":%q,"human_note":%q,"accepted_turns":0,"journal":{},"input_queue":[],"queue_revision":0,"next_turn_sequence":0,"next_queue_entry_sequence":0,"budget_reservations":{},"pending_executions":{}}`, meta.ID, note))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			read, present, err := ReadCanonicalHumanNote(stateDir, meta.ID)
			if err != nil || !present || read != note {
				t.Fatalf("read = %q, %v, %v", read, present, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatal("read helper rewrote journal")
			}
			restored, err := RestoreSessionFromMeta(s.client, s.profile, s.env, meta, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if got := restored.Meta().HumanNote; got != note {
				t.Fatalf("restored metadata = %q, want %q", got, note)
			}
			if got, _ := restored.notesSnapshot(); got != note {
				t.Fatalf("restored notes = %q, want %q", got, note)
			}
			context := restored.notesContextBlock()
			if strings.Contains(context, "stale-sentinel") {
				t.Fatal("model context includes stale metadata sentinel")
			}
			if note != "" && !strings.Contains(context, note) {
				t.Fatal("committed sentinel missing from model context")
			}
			snapshot := restored.clientMutations.Snapshot()
			*snapshot.HumanNote = "mutated copy"
			if got, _ := restored.notesSnapshot(); got != note {
				t.Fatal("snapshot clone aliases canonical authority")
			}
		})
	}
}

// A refused atomic save changes neither storage nor publication.
func TestSetHumanNoteRefusalDoesNotPublish(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "note one"); !isHumanNoteConflict(err) {
		t.Fatalf("refusal = %v", err)
	}
	if note, _ := s.notesSnapshot(); note != "" {
		t.Fatalf("refused note = %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 0 {
		t.Fatal("refused save queued notification")
	}
	for len(s.Events()) > 0 {
		if ev := <-s.Events(); ev.Kind == events.EventNotesUpdated || ev.Kind == events.EventSteeringInjected {
			t.Fatalf("refused save emitted %s", ev.Kind)
		}
	}
}

func TestSetHumanNoteRejectedReplayKeepsNewer(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "old"); !isHumanNoteConflict(err) {
		t.Fatalf("refusal = %v", err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.InterruptFence = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("newer", "latest"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("save", "old"); !isHumanNoteConflict(err) {
		t.Fatalf("rejected replay = %v", err)
	}
	if note, _ := s.notesSnapshot(); note != "latest" {
		t.Fatalf("rejected retry changed note to %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("rejected retry queued notification")
	}
}

// TestNotesPersistenceFailureBlocksSuccessJournal verifies F4: a metadata
// persistence failure surfaces with no success journaled: human-note journal
// persistence and URL metadata persistence each use their actual filesystem seam.
func TestNotesPersistenceFailureBlocksSuccessJournal(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	injected := errors.New("injected meta save failure")
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return injected }
	s.cfg.testOnly.notesAutoSaveFault = func() error { return injected }
	if _, err := s.SetHumanNote("outer-f4a", "doomed note"); err == nil {
		t.Fatalf("human save err = %v, want injected failure", err)
	}
	if _, ok := s.clientMutations.Snapshot().Journal["outer-f4a"]; !ok {
		t.Fatalf("outer record missing after failed save (reservation must survive for retry)")
	} else if s.clientMutations.Snapshot().Journal["outer-f4a"].OperationState == mutationstore.OperationApplied {
		t.Fatalf("failed save journaled applied success")
	}
	s.clientMutations.Faults = mutationstore.Faults{}
	entry, err := s.addSessionURL("https://x.test/y", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := s.RemoveSessionURL("outer-f4b", entry.ID); !errors.Is(err, injected) {
		t.Fatalf("url remove err = %v, want injected failure", err)
	}
	if rec, ok := s.clientMutations.Snapshot().Journal["outer-f4b"]; ok &&
		rec.OperationState == mutationstore.OperationApplied {
		t.Fatalf("failed url remove journaled applied success")
	}
	// Recovery completes the durable write: with the fault cleared, the
	// still-owned reservation's retry persists and journals success.
	s.cfg.testOnly.notesAutoSaveFault = nil
	if _, err := s.SetHumanNote("outer-f4a", "doomed note"); err != nil {
		t.Fatalf("retry after fault cleared: %v", err)
	}
	if rec := s.clientMutations.Snapshot().Journal["outer-f4a"]; rec.OperationState != mutationstore.OperationApplied {
		t.Fatalf("retry state = %q, want applied", rec.OperationState)
	}
}

func TestFailedNoteSaveRetryDelivers(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("failed rename") }
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("missing fault")
	}
	if note, _ := s.notesSnapshot(); note != "" {
		t.Fatalf("failed save stored %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 0 {
		t.Fatal("failed save queued notification")
	}
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("save", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Note != "sentinel" {
		t.Fatalf("retry = %+v", response)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("retry lost or duplicated notification")
	}
	nextNotesEvent(t, s, events.EventNotesUpdated)
}

func TestNotesSingleIdentitySurvivesAcceptedRestart(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", "sentinel")
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("save", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.ClientMutationID != "save" {
		t.Fatalf("receipt = %+v", response.Receipt)
	}
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.Journal) != 1 || len(snapshot.SteeringOrder) != 1 || snapshot.SteeringOrder[0] != "save" {
		t.Fatalf("nested or duplicate mutation: %v", snapshot.SteeringOrder)
	}
	rebuilt := clientSteeringFromSnapshot(snapshot)
	if len(rebuilt) != 1 || rebuilt[0].ClientMutationID != "save" || rebuilt[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("rebuilt steering = %+v", rebuilt)
	}
}

// Both equal resaves and rewrites must preserve an explicit empty result.
func TestHumanNoteRecordedResultSurvivesNewerWrites(t *testing.T) {
	t.Parallel()
	for _, original := range []string{"A", ""} {
		for _, rewrite := range []bool{false, true} {
			t.Run(original+map[bool]string{false: "/noop", true: "/rewrite"}[rewrite], func(t *testing.T) {
				s := newDurableHumanNoteSession(t)
				if _, err := s.SetHumanNote("seed", "seed"); err != nil {
					t.Fatal(err)
				}
				saveHumanNoteWithLostResponse(t, s, "original", original)
				reloadHumanNoteStore(t, s)
				if rewrite {
					if _, err := s.SetHumanNote("intervening", "X"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.SetHumanNote("fresh", original); err != nil {
					t.Fatal(err)
				}
				if _, err := s.SetHumanNote("latest", "D"); err != nil {
					t.Fatal(err)
				}
				reloadHumanNoteStore(t, s)
				before := len(s.clientMutations.Snapshot().SteeringOrder)
				drainNotesEvents(s)
				replay, err := s.SetHumanNote("original", original)
				if err != nil {
					t.Fatal(err)
				}
				if replay.Note != original || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
					t.Fatalf("replay = %+v", replay)
				}
				if note, _ := s.notesSnapshot(); note != "D" {
					t.Fatalf("retry reverted note to %q", note)
				}
				if len(s.clientMutations.Snapshot().SteeringOrder) != before {
					t.Fatal("retry duplicated notification")
				}
				select {
				case ev := <-s.Events():
					if ev.Kind == events.EventNotesUpdated {
						t.Fatal("replay emitted update")
					}
				default:
				}
			})
		}
	}
}

func TestHumanNoteFailedRewritePreservesEarlierRecordedResult(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("latest", "X"); err != nil {
		t.Fatal(err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("failed rewrite") }
	if _, err := s.SetHumanNote("rewrite", "A"); err == nil {
		t.Fatal("missing fault")
	}
	reloadHumanNoteStore(t, s)
	replay, err := s.SetHumanNote("first", "A")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Note != "A" {
		t.Fatalf("recorded response = %+v", replay)
	}
	if note, _ := s.notesSnapshot(); note != "X" {
		t.Fatalf("failed rewrite/retry changed note to %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 2 {
		t.Fatal("failed rewrite or replay queued notification")
	}
}

// The original mutation owns the note and its notification after the atomic rename.
func TestHumanNoteLostResponseSameValueSaveDoesNotAdopt(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "first", "sentinel")
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("second", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Note != "sentinel" || response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	reloadHumanNoteStore(t, s)
	if _, err := s.SetHumanNote("third", "sentinel"); err != nil {
		t.Fatal(err)
	}
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 1 || len(snapshot.SteeringOrder) != 1 || snapshot.SteeringOrder[0] != "first" {
		t.Fatalf("duplicate notification: %+v", snapshot.SteeringOrder)
	}
	if snapshot.Journal["first"].SteeringKind != events.SteeringKindHumanNote {
		t.Fatal("lost typed notification")
	}
}

func TestHumanNoteNoOpFailureDoesNotSpendNotification(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "sentinel"); err != nil {
		t.Fatal(err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("noop rename failure") }
	if _, err := s.SetHumanNote("second", "sentinel"); err == nil {
		t.Fatal("missing fault")
	}
	reloadHumanNoteStore(t, s)
	if _, err := s.SetHumanNote("second", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("notification ownership changed: %v", got)
	}
}

func TestHumanNoteNoOpUnderFencePreservesAcceptedNotification(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "sentinel"); err != nil {
		t.Fatal(err)
	}
	fenceHumanNoteSaves(t, s)
	response, err := s.SetHumanNote("second", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	if _, err := s.SetHumanNote("third", "different"); !isHumanNoteConflict(err) {
		t.Fatalf("changed save = %v", err)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("fence changed accepted work: %v", got)
	}
}

func TestHumanNoteAtomicNoOpHeldAndConsumedReceipt(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.SteeringHeld = true; return nil }); err != nil {
		t.Fatal(err)
	}
	first, err := s.SetHumanNote("save", " sentinel ")
	if err != nil {
		t.Fatal(err)
	}
	same, err := s.SetHumanNote("same", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if first.Note != "sentinel" || first.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("accepted = %+v", first)
	}
	if same.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", same)
	}
	snapshot := s.clientMutations.Snapshot()
	if !snapshot.SteeringHeld || len(snapshot.SteeringOrder) != 1 || len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("held noop state = %+v", snapshot)
	}
	if _, err := s.SetHumanNote("save", " sentinel "); err != nil {
		t.Fatal(err)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("replay unparked steering")
	}
	if turnID, ok := s.claimSteeringCarrierTurn(); ok {
		t.Fatalf("held notification claimed carrier %q", turnID)
	}
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("different raw payload reused ID")
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.SteeringHeld = false; return nil }); err != nil {
		t.Fatal(err)
	}
	drained := s.drainSteering()
	if len(drained) != 1 || drained[0].Kind != events.SteeringKindHumanNote || drained[0].ClientMutationID != "save" {
		t.Fatalf("drained = %+v", drained)
	}
	if s.consumeSteeringMessage(drained[0]) == steeringAppendFailed {
		t.Fatal("steering consumption failed")
	}
	replay, err := s.SetHumanNote("save", " sentinel ")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Receipt.ProjectionState != appwire.MutationProjectionReflected || len(s.clientMutations.Snapshot().PendingExecutions) != 0 {
		t.Fatalf("consumed receipt = %+v", replay)
	}
}

func TestSetHumanNoteJournalFaultRetryDeliversWithoutRewrite(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", " note\nvalue ")
	if note, _ := s.notesSnapshot(); note != "note\nvalue" {
		t.Fatalf("committed note = %q", note)
	}
	reloadHumanNoteStore(t, s)
	replay, err := s.SetHumanNote("save", " note\nvalue ")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Note != "note\nvalue" || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay = %+v", replay)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("retry duplicated notification")
	}
}

func TestSetHumanNoteJournalFaultInterveningSaveKeepsNewer(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", "note A")
	reloadHumanNoteStore(t, s)
	if _, err := s.SetHumanNote("newer", "note B"); err != nil {
		t.Fatal(err)
	}
	replay, err := s.SetHumanNote("save", "note A")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Note != "note A" {
		t.Fatalf("recorded response = %+v", replay)
	}
	if note, _ := s.notesSnapshot(); note != "note B" {
		t.Fatalf("retry reverted note to %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 2 {
		t.Fatal("retry duplicated notification")
	}
}

func TestHumanNoteCommittedErrorPublishesAcceptance(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	drainNotesEvents(s)
	saveHumanNoteWithLostResponse(t, s, "save", "sentinel")
	updates := 0
	for len(s.Events()) > 0 {
		event := <-s.Events()
		if event.Kind == events.EventNotesUpdated {
			data, ok := event.Data.(events.NotesUpdatedData)
			if !ok || data.HumanNote != "sentinel" {
				t.Fatalf("publication = %+v", event.Data)
			}
			updates++
		}
	}
	if updates != 1 {
		t.Fatalf("committed save published %d updates, want 1", updates)
	}
	if queue := s.SteeringQueueSnapshot(); len(queue) != 1 {
		t.Fatalf("committed save reflected %d notifications", len(queue))
	}
}

// A definite refusal records no write; a fresh request after the fence lifts
// can accept the note. Reusing the rejected ID remains a definite rejection.
func TestSetHumanNoteFreshIDAfterRefusal(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("first", "sentinel"); !isHumanNoteConflict(err) {
		t.Fatalf("refusal = %v", err)
	}
	if note, _ := s.notesSnapshot(); note != "" {
		t.Fatalf("refusal stored %q", note)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.InterruptFence = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("first", "sentinel"); !isHumanNoteConflict(err) {
		t.Fatalf("rejected replay = %v", err)
	}
	if _, err := s.SetHumanNote("second", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("third", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "second" {
		t.Fatalf("notification = %v", got)
	}
}

func TestSetHumanNoteFreshIDAfterUncertainCommit(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "first", "sentinel")
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("second", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("notification = %v", got)
	}
}

func TestSetHumanNoteFreshIDDifferentValueKeepsNewer(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("second", "B"); err != nil {
		t.Fatal(err)
	}
	response, err := s.SetHumanNote("third", "A")
	if err != nil {
		t.Fatal(err)
	}
	if response.Note != "A" {
		t.Fatalf("new write = %+v", response)
	}
	if note, _ := s.notesSnapshot(); note != "A" {
		t.Fatalf("new write did not win: %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 3 {
		t.Fatal("distinct transition lost notification")
	}
}

func TestHumanNoteConcurrentSameValueNotifiesOnce(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			response, err := s.SetHumanNote(fmt.Sprintf("save-%d", i), " shared\nvalue ")
			if err != nil {
				t.Error(err)
				return
			}
			if response.Note != "shared\nvalue" {
				t.Errorf("response = %+v", response)
			}
		})
	}
	wg.Wait()
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.Journal) != 8 || len(snapshot.PendingExecutions) != 1 || len(snapshot.SteeringOrder) != 1 {
		t.Fatalf("same-value saves = %d records, %v steering", len(snapshot.Journal), snapshot.SteeringOrder)
	}
	updates := 0
	for len(s.Events()) > 0 {
		if ev := <-s.Events(); ev.Kind == events.EventNotesUpdated {
			updates++
		}
	}
	if updates != 1 {
		t.Fatalf("same-value updates = %d", updates)
	}
	reloadHumanNoteStore(t, s)
	if note, _ := s.notesSnapshot(); note != "shared\nvalue" {
		t.Fatalf("restored note = %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("restore duplicated notification")
	}
}

// Stored note surfaces and legacy restore.

func TestSetAgentNoteStoresSeparately(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	if _, changed := s.setAgentNote("agent work"); !changed {
		t.Fatalf("agent set not reported as change")
	}
	human, agent := s.notesSnapshot()
	if human != "" || agent != "agent work" {
		t.Fatalf("notes = %q, %q; want empty human, agent stored", human, agent)
	}
}

func assertNoControls(t *testing.T, surface, text string) {
	t.Helper()
	for _, r := range text {
		if unicode.IsControl(r) {
			t.Fatalf("%s = %q carries control rune %U", surface, text, r)
		}
	}
}

func TestStoredNoteSurfacesCarryNoTerminalControls(t *testing.T) {
	t.Parallel()
	const payload = "\x1b]0;owned\x07note\u009b31m\x7f"

	t.Run("human note", func(t *testing.T) {
		s := newNotesToolSession(t)
		response, err := s.SetHumanNote("outer-controls", payload)
		if err != nil {
			t.Fatalf("SetHumanNote: %v", err)
		}
		assertNoControls(t, "stored human note", response.Note)
		canonical, _ := s.notesSnapshot()
		assertNoControls(t, "canonical human note", canonical)
		queue := s.SteeringQueueSnapshot()
		if len(queue) != 1 {
			t.Fatalf("steering queue length = %d, want 1", len(queue))
		}
		assertNoControls(t, "human-note steering text", queue[0].Text)
		if !strings.Contains(response.Note, "note") {
			t.Fatalf("stored human note %q lost the printable part of the input", response.Note)
		}
	})

	t.Run("agent note", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		stored, changed := s.setAgentNote(payload)
		if !changed {
			t.Fatal("setAgentNote reported no change")
		}
		assertNoControls(t, "stored agent note", stored)
		if !strings.Contains(stored, "note") {
			t.Fatalf("stored agent note %q lost the printable part of the input", stored)
		}
	})

	t.Run("URL label", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.addSessionURL("https://x.test/y", payload)
		if err != nil {
			t.Fatalf("addSessionURL: %v", err)
		}
		assertNoControls(t, "stored URL label", entry.Label)
		if !strings.Contains(entry.Label, "note") {
			t.Fatalf("stored URL label %q lost the printable part of the input", entry.Label)
		}
	})

	t.Run("web URL", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.addSessionURL("https://x.test/\x1b]0;owned\x07", "")
		if err != nil {
			// Rejecting the URL outright is an equally safe outcome; what must
			// never happen is a stored value that carries the sequence.
			return
		}
		assertNoControls(t, "stored web URL", entry.URL)
	})

	t.Run("file path", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.addSessionURL("a\x1bb.md", "")
		if err != nil {
			return
		}
		assertNoControls(t, "stored file URL", entry.URL)
	})
}

// The load boundary must also clean legacy notes and labels persisted raw.
func TestRestoredLegacyNotesCarryNoTerminalControls(t *testing.T) {
	t.Parallel()
	const payload = "\x1b]0;owned\x07note\u009b31m\u0085\x7f"
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()

	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "test",
		Model:     "gpt-5.2",
		AgentNote: payload,
		SessionURLs: []schema.SessionURL{{
			ID:    "u\x1b1",
			URL:   "https://x.test/a\u0085b\u009b31m",
			Label: payload,
		}},
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	// Human notes are canonical in the journal, independently of metadata.
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		note := payload
		snapshot.HumanNote = &note
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	client, _ := agenttest.OpenAIClient(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	restored := sess.Meta()
	assertNoControls(t, "restored agent note", restored.AgentNote)
	assertNoControls(t, "restored human note", restored.HumanNote)
	if !strings.Contains(restored.AgentNote, "note") {
		t.Fatalf("restored agent note %q lost its printable text", restored.AgentNote)
	}
	if len(restored.SessionURLs) != 1 {
		t.Fatalf("restored URL list = %d entries, want 1", len(restored.SessionURLs))
	}
	assertNoControls(t, "restored URL", restored.SessionURLs[0].URL)
	assertNoControls(t, "restored URL id", restored.SessionURLs[0].ID)
	assertNoControls(t, "restored URL label", restored.SessionURLs[0].Label)

	human, agentNote, urls, _ := sess.notesProjectionSnapshot()
	assertNoControls(t, "projection human note", human)
	assertNoControls(t, "projection agent note", agentNote)
	for _, entry := range urls {
		assertNoControls(t, "projection URL", entry.URL)
		assertNoControls(t, "projection URL id", entry.ID)
		assertNoControls(t, "projection URL label", entry.Label)
	}

	// The two disk readers the hub uses must hand back clean text as well: the
	// roster reads the file directly and never goes through a Session.
	if note, _, err := ReadCanonicalHumanNote(stateDir, sessionID); err != nil {
		t.Fatalf("ReadCanonicalHumanNote: %v", err)
	} else {
		assertNoControls(t, "strict reader note", note)
	}
	if note, present, err := ReadPersistedHumanNote(stateDir, sessionID); err != nil || !present {
		t.Fatalf("ReadPersistedHumanNote = (%q, %v, %v), want a present note", note, present, err)
	} else {
		assertNoControls(t, "light reader note", note)
	}
}

func TestReplayedLegacyHumanNoteIsSanitized(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	const payload = "\x1b]0;owned\x07replayed\u009b31m\x7f"

	if _, err := s.SetHumanNote("outer-legacy", payload); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	// Simulate a journal written by a binary that predates the write-path strip:
	// the record's Result is what a replay hands back, and it was stored raw.
	raw, err := json.Marshal(appwire.NotesHumanSetResponse{Note: payload})
	if err != nil {
		t.Fatalf("marshal legacy result: %v", err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		record := snapshot.Journal["outer-legacy"]
		record.Result = raw
		snapshot.Journal["outer-legacy"] = record
		return nil
	}); err != nil {
		t.Fatalf("record legacy human note result: %v", err)
	}

	response, err := s.SetHumanNote("outer-legacy", payload)
	if err != nil {
		t.Fatalf("replayed SetHumanNote: %v", err)
	}
	assertNoControls(t, "replayed response note", response.Note)
	if response.Note != notes.NormalizeWhiteboard(payload) {
		t.Fatalf("replayed response note = %q, want the normalized %q", response.Note, notes.NormalizeWhiteboard(payload))
	}
}

// A legacy journal's pending steering entry holds the text reconstructed at its
// original write. It is rebuilt into the live steering queue on restore and
// reaches both the model and the transcript, so the rebuild strips it like every
// other load path.
func TestRestoredLegacySteeringTextCarriesNoControls(t *testing.T) {
	t.Parallel()
	const payload = "human updated their whiteboard: legacy\x1b]0;owned\x07\u0085note"
	snapshot := mutationstore.Snapshot{
		SteeringOrder: []string{"cm_legacy"},
		PendingExecutions: mutationstore.PendingExecutions{
			"cm_legacy": appwire.PendingMutation{
				ExecutionState: "accepted",
				Input:          []appwire.InputItem{{Type: "text", Text: payload}},
			},
		},
	}

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	for _, r := range entries[0].Text {
		if unicode.IsControl(r) && r != '\n' {
			t.Fatalf("rebuilt steering text = %q carries control rune %U", entries[0].Text, r)
		}
	}
	if !strings.Contains(entries[0].Text, "legacy") {
		t.Fatalf("rebuilt steering text %q lost its content", entries[0].Text)
	}
}

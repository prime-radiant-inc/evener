package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Tool tests run against the real session registry without a transcript.
func newNotesToolSession(t *testing.T) *Session {
	t.Helper()
	return newNotesSession(t, SessionConfig{testOnly: sharingHostProbe(testConfig{})})
}

func newNotesSession(t *testing.T, cfg SessionConfig) *Session {
	t.Helper()
	c, _ := agenttest.OpenAIClient()
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func restoreSeededNotesSession(t *testing.T, stateDir string, meta schema.SessionMeta) *Session {
	t.Helper()
	c, _ := agenttest.OpenAIClient()
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	return restored
}

func resumeNotesSession(t *testing.T, live *Session, meta schema.SessionMeta) *Session {
	t.Helper()
	restored, err := RestoreSessionFromMeta(live.client, NewOpenAIProfile("gpt-5.2"), live.env, meta, live.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	return restored
}

// notesToolExec invokes a notes tool through the session registry.
func notesToolExec(ctx context.Context, t *testing.T, s *Session, id, name string, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res := s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{
		ID:        id,
		Name:      name,
		Arguments: json.RawMessage(raw),
	})
	if res.IsError {
		t.Fatalf("%s: unexpected error: %s", name, res.Output)
	}
	return res.Output
}

// modelBoundText joins the messages replay.Expand would send to a provider for
// the session's current history, so a test can assert on exactly what the model
// would receive.
func modelBoundText(s *Session) string {
	turns := residentHistoryCopy(s)
	var b strings.Builder
	for _, m := range replay.Expand(turns, replay.Scope{}) {
		b.WriteString(m.Text())
		b.WriteString("\n")
	}
	return b.String()
}

func userRoleTextMessages(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		if text := m.Text(); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func hasToolResultNamed(msgs []llm.Message, name string) bool {
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name == name {
				return true
			}
		}
	}
	return false
}

// agentNoteForTest reads the stored agent note under the session lock.
func (s *Session) agentNoteForTest() string {
	return testNotesStagedAgentNote(s)
}

// nextNotesEvent returns the next NOTES_UPDATED or URLS_UPDATED event payload.
func nextNotesEvent(t *testing.T, sess *Session, want events.EventKind) events.EventData {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatalf("session event stream closed before %s", want)
			}
			if ev.Kind != want {
				continue
			}
			return ev.Data
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func newDurableHumanNoteSession(t *testing.T) *Session {
	t.Helper()
	s := newNotesToolSession(t)
	s.stateDir = t.TempDir()
	store, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	return s
}

func isHumanNoteConflict(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeConflict
}

func saveHumanNoteWithLostResponse(t *testing.T, s *Session, id, note string) {
	t.Helper()
	s.clientMutations.Faults.AfterEffectSnapshotRename = func() error { return errors.New("lost response") }
	if _, err := s.SetHumanNote(id, note); err == nil {
		t.Fatal("missing fault")
	}
}

func reloadHumanNoteStore(t *testing.T, s *Session) {
	t.Helper()
	store, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	s.restoreDurableClientMutationQueues()
}

// newTestNotesSession builds a minimal Session with the given working
// directory and empty notes state.
func newTestNotesSession(t *testing.T, cwd string) *Session {
	t.Helper()
	return &Session{env: execenv.NewLocalExecutionEnvironment(cwd)}
}

func testNotesStagedAgentNote(s *Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes.StagedAgentNoteLocked()
}

func testNotesStageAgentNote(s *Session, note string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes.StageAgentNoteLocked(note)
}

func testNotesRemoveURL(s *Session, id string) bool {
	s.mu.Lock()
	removed := s.notes.StageURLRemoveLocked(id)
	s.mu.Unlock()
	if removed {
		s.publishNotesStandaloneCommit()
	}
	return removed
}

func testNotesSnapshotAll(s *Session) (human, agent string, urls []schema.SessionURL) {
	human, agent, urls, _ = s.notesProjectionSnapshot()
	return human, agent, urls
}

func testNotesSnapshotNotes(s *Session) (human, agent string) {
	human, agent, _ = testNotesSnapshotAll(s)
	return human, agent
}

func testNotesContextBlock(s *Session) string {
	return notes.ContextBlock(s.notesProjectionSnapshot())
}

func testNotesContextBlockForModel(s *Session) string {
	return replay.EscapeNotesContextBlock(testNotesContextBlock(s))
}

// Direct store fixtures publish without a metadata save.
func (s *Session) setAgentNote(note string) (stored string, changed bool) {
	stored, changed = testNotesStageAgentNote(s, note)
	s.publishNotesStandaloneCommit()
	return stored, changed
}

// sessionURLsForTest returns a copy of the session's URL list.
func (s *Session) sessionURLsForTest() []schema.SessionURL {
	return s.SessionURLsForTest()
}

// drainNotesEvents clears the seeded mutations' events so a later assertion
// that a rejected save emitted nothing cannot trip over seed traffic.
func drainNotesEvents(s *Session) {
	for {
		select {
		case _, open := <-s.Events():
			if !open {
				return
			}
		default:
			return
		}
	}
}

var errParkedNotesSave = errors.New("injected meta save failure")

func mustAddNotesURL(t *testing.T, s *Session, rawURL, label string) schema.SessionURL {
	t.Helper()
	entry, err := s.AddSessionURLForTest(rawURL, label)
	if err != nil {
		t.Fatalf("AddURL(%q): %v", rawURL, err)
	}
	return entry
}

func mustSetHumanNote(t *testing.T, s *Session, id, note string) appwire.NotesHumanSetResponse {
	t.Helper()
	resp, err := s.SetHumanNote(id, note)
	if err != nil {
		t.Fatalf("SetHumanNote(%q): %v", id, err)
	}
	return resp
}

func newCommittedNotesSession(t *testing.T) *Session {
	t.Helper()
	s := newDurableHumanNoteSession(t)
	mustSetHumanNote(t, s, "seed-human", "committed human note")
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
	human, agent, urls := testNotesSnapshotAll(s)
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
	checkParked := func(t *testing.T, s *Session, label string, fault *func() error, mutate func() error, want notesCut, absent, present []string, verify func(error)) {
		t.Helper()
		drainNotesEvents(s)
		release := parkNotesSave(t, fault, mutate)
		meta, snapshot, toolOutput := readNotesReaders(t, s)
		for _, text := range absent {
			if strings.Contains(toolOutput, text) {
				t.Errorf("notes_read output carried %q while %s save was parked:\n%s", text, label, toolOutput)
			}
		}
		for _, text := range present {
			if !strings.Contains(toolOutput, text) {
				t.Errorf("notes_read output dropped %q while %s save was parked:\n%s", text, label, toolOutput)
			}
		}
		mutationErr := release(errParkedNotesSave)
		assertNotesCutCommitted(t, "Meta() while the "+label+" save was parked", meta, want)
		assertNotesCutCommitted(t, "notesSnapshotAll() while the "+label+" save was parked", snapshot, want)
		verify(mutationErr)
	}

	t.Run("agent-note", func(t *testing.T) {
		s := newCommittedNotesSession(t)
		if _, _, _, _, err := s.notes.MutateAgentNote(s.notesHost(), "committed agent note"); err != nil {
			t.Fatal(err)
		}
		want := notesCut{human: "committed human note", agent: "committed agent note"}
		checkParked(t, s, "agent-note", attachNotesMetaFault(s), func() error {
			_, _, _, _, err := s.notes.MutateAgentNote(s.notesHost(), "tentative agent note")
			return err
		}, want, []string{"tentative agent note"}, []string{"committed agent note"}, func(err error) {
			assertNotesSaveRejected(t, s, err, want)
		})
	})

	t.Run("url-add", func(t *testing.T) {
		s := newCommittedNotesSession(t)
		committed, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://committed.test/committed", "committed")
		if err != nil {
			t.Fatal(err)
		}
		want := notesCut{human: "committed human note", urls: []schema.SessionURL{committed}}
		checkParked(t, s, "URL-add", attachNotesMetaFault(s), func() error {
			_, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://tentative.test/tentative", "tentative")
			return err
		}, want, []string{"tentative.test"}, []string{"committed.test/committed"}, func(err error) {
			assertNotesSaveRejected(t, s, err, want)
		})
	})

	t.Run("url-remove", func(t *testing.T) {
		s := newCommittedNotesSession(t)
		keep, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://committed.test/keep", "keep")
		if err != nil {
			t.Fatal(err)
		}
		doomed, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://committed.test/doomed", "doomed")
		if err != nil {
			t.Fatal(err)
		}
		want := notesCut{human: "committed human note", urls: []schema.SessionURL{keep, doomed}}
		checkParked(t, s, "URL-remove", attachNotesMetaFault(s), func() error {
			removed, _, err := s.notes.MutateURLRemove(s.notesHost(), doomed.ID)
			if err == nil && !removed {
				return errors.New("parked removal did not remove the entry")
			}
			return err
		}, want, nil, []string{keep.URL, doomed.URL}, func(err error) {
			assertNotesSaveRejected(t, s, err, want)
		})
	})

	// The human note commits at the journal's effect-snapshot rename.
	t.Run("human-note", func(t *testing.T) {
		s := newDurableHumanNoteSession(t)
		mustSetHumanNote(t, s, "seed-human", "committed human note")
		want := notesCut{human: "committed human note"}
		checkParked(t, s, "human-note", &s.clientMutations.Faults.BeforeEffectSnapshotRename, func() error {
			_, err := s.SetHumanNote("tentative-human", "tentative human note")
			return err
		}, want, []string{"tentative human note"}, []string{"committed human note"}, func(mutationErr error) {
			// Guard against a vacuous pass: the mutation must really be in flight.
			if _, ok := s.clientMutations.Snapshot().Journal["tentative-human"]; !ok {
				t.Fatalf("the parked human-note mutation left no journal record, so the window under test is not real")
			}
			wire, ok := errors.AsType[appwire.WireError](mutationErr)
			data, hasData := appwire.ErrorDataOf(wire.Data)
			if !ok || wire.Code != appwire.CodeInternalError || !hasData || data.MutationOutcome != appwire.MutationOutcomeUnknown || data.ClientMutationID != "tentative-human" {
				t.Errorf("parked human-note mutation error = %+v, want an uncertain save", mutationErr)
			}
			if canonical, _ := testNotesSnapshotNotes(s); canonical != want.human {
				t.Errorf("canonical human note after rejected save = %q, want %q", canonical, want.human)
			}
			assertNotesRollback(t, s, want)
		})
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
	release := parkNotesSave(t, attachNotesMetaFault(s), mutate)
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
		if _, _, _, _, err := s.notes.MutateAgentNote(s.notesHost(), "committed agent note"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://committed.test/x", "committed"); err != nil {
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
			_, _, _, _, err := s.notes.MutateAgentNote(s.notesHost(), "tentative agent note")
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
			_, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://tentative.test/added", "added")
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
// failed. The mutators hold notesRuntime.mu across that window and this call site
// holds it too, but the property is pinned at the store level so a future caller
// without the lock cannot reintroduce the leak.
func TestNotesProjectionPublishesTheCommittedCutNotTheStagingStore(t *testing.T) {
	t.Parallel()
	s := newCommittedNotesSession(t)
	if _, _, _, _, err := s.notes.MutateAgentNote(s.notesHost(), "committed agent note"); err != nil {
		t.Fatal(err)
	}

	// Simulate a mutator that staged a value and has not saved it: this is the
	// state a publish that read the live store would capture.
	testNotesStageAgentNote(s, "tentative agent note")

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
	fault  func() error
}

func (fs *notesRenameFailureFS) Rename(old, newPath string) error {
	if fs.before != nil {
		fs.before()
	}
	if fs.fault != nil {
		if err := fs.fault(); err != nil {
			return err
		}
	}
	if fs.fail {
		return fs.err
	}
	return fs.Fs.Rename(old, newPath)
}

func attachNotesMetaFault(s *Session) *func() error {
	fs := &notesRenameFailureFS{Fs: afero.NewOsFs()}
	s.cfg.testOnly.metaFS = fs
	return &fs.fault
}

func TestNotesMetadataFailureCannotEscapeAutosave(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"agent-note", "url-add", "url-remove", "url-rpc-remove"} {
		t.Run(operation, func(t *testing.T) {
			s := newNotesToolSession(t)
			s.stateDir = t.TempDir()
			s.setAgentNote("committed note")
			entry := mustAddNotesURL(t, s, "https://example.com/committed", "committed label")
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
				frame = "MutateAgentNote"
				mutate = func() error {
					_, _, _, _, err := s.notes.MutateAgentNote(s.notesHost(), "rejected note")
					return err
				}
			case "url-add":
				frame = "MutateURLAdd"
				mutate = func() error {
					_, _, err := s.notes.MutateURLAdd(s.notesHost(), "https://example.com/rejected", "rejected label")
					return err
				}
			case "url-remove":
				frame = "MutateURLRemove"
				mutate = func() error {
					_, _, err := s.notes.MutateURLRemove(s.notesHost(), entry.ID)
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
						for caller < len(lines) && (strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent/internal/locktrace.(*Mutex).") ||
							strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent.sessionNotesHost.SaveMetaAtomically(")) {
							caller += 2
						}
						if caller < len(lines) && strings.HasPrefix(lines[caller], "primeradiant.com/evener/agent/internal/notes.(*Runtime)."+frame+"(") {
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
			_, liveNote, liveURLs := testNotesSnapshotAll(s)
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
	human, _ := testNotesSnapshotNotes(s)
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
			mustSetHumanNote(t, s, "initial", "old")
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
			if live, _ := testNotesSnapshotNotes(s); live != want {
				t.Fatalf("live = %q, want %q", live, want)
			}
			if got := s.Meta().HumanNote; got != want {
				t.Fatalf("meta = %q, want %q", got, want)
			}
			reloadHumanNoteStore(t, s)
			response := mustSetHumanNote(t, s, "save", " new\nvalue ")
			if response.Note != "new\nvalue" || response.Receipt.ClientMutationID != "save" {
				t.Fatalf("response = %+v", response)
			}
			mustSetHumanNote(t, s, "newer", "latest")
			replay := mustSetHumanNote(t, s, "save", " new\nvalue ")
			if replay.Note != "new\nvalue" || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("replay = %+v", replay)
			}
			if live, _ := testNotesSnapshotNotes(s); live != "latest" {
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
	reloadHumanNoteStore(t, s)
	store := s.clientMutations
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("recovery bypassed effect fence")
	}
	if human, _ := testNotesSnapshotNotes(s); human != "" {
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
			if got, _ := testNotesSnapshotNotes(restored); got != note {
				t.Fatalf("restored notes = %q, want %q", got, note)
			}
			context := testNotesContextBlock(restored)
			if strings.Contains(context, "stale-sentinel") {
				t.Fatal("model context includes stale metadata sentinel")
			}
			if note != "" && !strings.Contains(context, note) {
				t.Fatal("committed sentinel missing from model context")
			}
			snapshot := restored.clientMutations.Snapshot()
			*snapshot.HumanNote = "mutated copy"
			if got, _ := testNotesSnapshotNotes(restored); got != note {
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
	if note, _ := testNotesSnapshotNotes(s); note != "" {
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
	mustSetHumanNote(t, s, "newer", "latest")
	if _, err := s.SetHumanNote("save", "old"); !isHumanNoteConflict(err) {
		t.Fatalf("rejected replay = %v", err)
	}
	if note, _ := testNotesSnapshotNotes(s); note != "latest" {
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
	metaFault := attachNotesMetaFault(s)
	*metaFault = func() error { return injected }
	if _, err := s.SetHumanNote("outer-f4a", "doomed note"); err == nil {
		t.Fatalf("human save err = %v, want injected failure", err)
	}
	if _, ok := s.clientMutations.Snapshot().Journal["outer-f4a"]; !ok {
		t.Fatalf("outer record missing after failed save (reservation must survive for retry)")
	} else if s.clientMutations.Snapshot().Journal["outer-f4a"].OperationState == mutationstore.OperationApplied {
		t.Fatalf("failed save journaled applied success")
	}
	s.clientMutations.Faults = mutationstore.Faults{}
	entry := mustAddNotesURL(t, s, "https://x.test/y", "")
	if _, err := s.RemoveSessionURL("outer-f4b", entry.ID); !errors.Is(err, injected) {
		t.Fatalf("url remove err = %v, want injected failure", err)
	}
	if rec, ok := s.clientMutations.Snapshot().Journal["outer-f4b"]; ok &&
		rec.OperationState == mutationstore.OperationApplied {
		t.Fatalf("failed url remove journaled applied success")
	}
	// Recovery completes the durable write: with the fault cleared, the
	// still-owned reservation's retry persists and journals success.
	*metaFault = nil
	mustSetHumanNote(t, s, "outer-f4a", "doomed note")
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
	if note, _ := testNotesSnapshotNotes(s); note != "" {
		t.Fatalf("failed save stored %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 0 {
		t.Fatal("failed save queued notification")
	}
	reloadHumanNoteStore(t, s)
	response := mustSetHumanNote(t, s, "save", "sentinel")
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
	response := mustSetHumanNote(t, s, "save", "sentinel")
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
				mustSetHumanNote(t, s, "seed", "seed")
				saveHumanNoteWithLostResponse(t, s, "original", original)
				reloadHumanNoteStore(t, s)
				if rewrite {
					mustSetHumanNote(t, s, "intervening", "X")
				}
				mustSetHumanNote(t, s, "fresh", original)
				mustSetHumanNote(t, s, "latest", "D")
				reloadHumanNoteStore(t, s)
				before := len(s.clientMutations.Snapshot().SteeringOrder)
				drainNotesEvents(s)
				replay := mustSetHumanNote(t, s, "original", original)
				if replay.Note != original || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
					t.Fatalf("replay = %+v", replay)
				}
				if note, _ := testNotesSnapshotNotes(s); note != "D" {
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
	mustSetHumanNote(t, s, "first", "A")
	mustSetHumanNote(t, s, "latest", "X")
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("failed rewrite") }
	if _, err := s.SetHumanNote("rewrite", "A"); err == nil {
		t.Fatal("missing fault")
	}
	reloadHumanNoteStore(t, s)
	replay := mustSetHumanNote(t, s, "first", "A")
	if replay.Note != "A" {
		t.Fatalf("recorded response = %+v", replay)
	}
	if note, _ := testNotesSnapshotNotes(s); note != "X" {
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
	response := mustSetHumanNote(t, s, "second", "sentinel")
	if response.Note != "sentinel" || response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	reloadHumanNoteStore(t, s)
	mustSetHumanNote(t, s, "third", "sentinel")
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
	mustSetHumanNote(t, s, "first", "sentinel")
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("noop rename failure") }
	if _, err := s.SetHumanNote("second", "sentinel"); err == nil {
		t.Fatal("missing fault")
	}
	reloadHumanNoteStore(t, s)
	mustSetHumanNote(t, s, "second", "sentinel")
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("notification ownership changed: %v", got)
	}
}

func TestHumanNoteNoOpUnderFencePreservesAcceptedNotification(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	mustSetHumanNote(t, s, "first", "sentinel")
	fenceHumanNoteSaves(t, s)
	response := mustSetHumanNote(t, s, "second", "sentinel")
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
	first := mustSetHumanNote(t, s, "save", " sentinel ")
	same := mustSetHumanNote(t, s, "same", "sentinel")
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
	mustSetHumanNote(t, s, "save", " sentinel ")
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
	replay := mustSetHumanNote(t, s, "save", " sentinel ")
	if replay.Receipt.ProjectionState != appwire.MutationProjectionReflected || len(s.clientMutations.Snapshot().PendingExecutions) != 0 {
		t.Fatalf("consumed receipt = %+v", replay)
	}
}

func TestSetHumanNoteJournalFaultRetryDeliversWithoutRewrite(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", " note\nvalue ")
	if note, _ := testNotesSnapshotNotes(s); note != "note\nvalue" {
		t.Fatalf("committed note = %q", note)
	}
	reloadHumanNoteStore(t, s)
	replay := mustSetHumanNote(t, s, "save", " note\nvalue ")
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
	mustSetHumanNote(t, s, "newer", "note B")
	replay := mustSetHumanNote(t, s, "save", "note A")
	if replay.Note != "note A" {
		t.Fatalf("recorded response = %+v", replay)
	}
	if note, _ := testNotesSnapshotNotes(s); note != "note B" {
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
	if note, _ := testNotesSnapshotNotes(s); note != "" {
		t.Fatalf("refusal stored %q", note)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.InterruptFence = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("first", "sentinel"); !isHumanNoteConflict(err) {
		t.Fatalf("rejected replay = %v", err)
	}
	mustSetHumanNote(t, s, "second", "sentinel")
	mustSetHumanNote(t, s, "third", "sentinel")
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "second" {
		t.Fatalf("notification = %v", got)
	}
}

func TestSetHumanNoteFreshIDAfterUncertainCommit(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "first", "sentinel")
	reloadHumanNoteStore(t, s)
	response := mustSetHumanNote(t, s, "second", "sentinel")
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
	mustSetHumanNote(t, s, "first", "A")
	mustSetHumanNote(t, s, "second", "B")
	response := mustSetHumanNote(t, s, "third", "A")
	if response.Note != "A" {
		t.Fatalf("new write = %+v", response)
	}
	if note, _ := testNotesSnapshotNotes(s); note != "A" {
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
	if note, _ := testNotesSnapshotNotes(s); note != "shared\nvalue" {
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
	human, agent := testNotesSnapshotNotes(s)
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
		response := mustSetHumanNote(t, s, "outer-controls", payload)
		assertNoControls(t, "stored human note", response.Note)
		canonical, _ := testNotesSnapshotNotes(s)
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
		entry := mustAddNotesURL(t, s, "https://x.test/y", payload)
		assertNoControls(t, "stored URL label", entry.Label)
		if !strings.Contains(entry.Label, "note") {
			t.Fatalf("stored URL label %q lost the printable part of the input", entry.Label)
		}
	})

	t.Run("web URL", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.AddSessionURLForTest("https://x.test/\x1b]0;owned\x07", "")
		if err != nil {
			// Rejecting the URL outright is an equally safe outcome; what must
			// never happen is a stored value that carries the sequence.
			return
		}
		assertNoControls(t, "stored web URL", entry.URL)
	})

	t.Run("file path", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.AddSessionURLForTest("a\x1bb.md", "")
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

	mustSetHumanNote(t, s, "outer-legacy", payload)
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

	response := mustSetHumanNote(t, s, "outer-legacy", payload)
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

func TestAddSessionURLDedupsCanonically(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	a := mustAddNotesURL(t, s, "docs/x.md", "first")
	b := mustAddNotesURL(t, s, "./docs/x.md", "second")
	if a.ID != b.ID || b.Label != "second" {
		t.Fatalf("dedup = %+v vs %+v, want same id with updated label", a, b)
	}
	if n := len(s.sessionURLsForTest()); n != 1 {
		t.Fatalf("list length = %d, want 1", n)
	}
}

func TestAddSessionURLRejectsOverCapAndBadScheme(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	if _, err := s.AddSessionURLForTest("gopher://x.test/y", ""); err == nil {
		t.Fatalf("bad scheme accepted")
	}
	for i := range 50 {
		mustAddNotesURL(t, s, fmt.Sprintf("https://x.test/%d", i), "")
	}
	if _, err := s.AddSessionURLForTest("https://x.test/overflow", ""); err == nil {
		t.Fatalf("51st URL accepted")
	}
}

func TestRemoveSessionURLByID(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	a := mustAddNotesURL(t, s, "https://x.test/y", "")
	if !testNotesRemoveURL(s, a.ID) {
		t.Fatalf("remove of %q returned false", a.ID)
	}
	if len(s.sessionURLsForTest()) != 0 {
		t.Fatalf("list not empty after remove")
	}
	if testNotesRemoveURL(s, a.ID) {
		t.Fatalf("second remove returned true")
	}
	if testNotesRemoveURL(s, "nonexistent") {
		t.Fatalf("remove of unknown id returned true")
	}
}

// A live session's URL add accepts file links in the retained artifacts and
// scratch roots the hub serves beside its working directory, and refuses a
// symlink that leaves those roots.
func TestSessionURLAddAcceptsServedRoots(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	outside := t.TempDir()
	s := newTestNotesSession(t, cwd)
	s.stateDir = t.TempDir()
	s.id = "034MXwo6BpPH0QQCgdICSf"
	artifacts, err := schema.SessionArtifactsDir(s.stateDir, s.id)
	if err != nil {
		t.Fatalf("SessionArtifactsDir: %v", err)
	}
	if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
		le.SetScratchIdentity(s.id, s.id)
	}
	scratch := sessionScratchDir(t, s)
	t.Cleanup(func() {
		if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
			_ = le.EndSessionScratch()
		}
	})
	artifactPath := filepath.Join(artifacts, "report.md")
	scratchPath := filepath.Join(scratch, "shot.png")
	outsidePath := filepath.Join(outside, "secret.md")
	for _, p := range []string{artifactPath, scratchPath, outsidePath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	escape := filepath.Join(artifacts, "escape.md")
	if err := os.Symlink(outsidePath, escape); err != nil {
		t.Fatal(err)
	}
	fileURL := func(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

	for _, raw := range []string{fileURL(artifactPath), fileURL(scratchPath)} {
		entry := mustAddNotesURL(t, s, raw, "")
		if entry.URL != raw {
			t.Fatalf("add %q stored %q, want %q", raw, entry.URL, raw)
		}
	}
	for _, raw := range []string{fileURL(outsidePath), fileURL(escape)} {
		if got, err := s.AddSessionURLForTest(raw, ""); err == nil {
			t.Fatalf("add %q = %q; want refusal", raw, got.URL)
		}
	}
}

// A disposable scratch directory is not the session's named scratch the hub
// advertises and serves, so links inside it are refused like any other path
// outside the served roots.
func TestSessionURLAddRefusesDisposableScratch(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, t.TempDir())
	s.stateDir = t.TempDir()
	s.id = "034MXwo6BpPH0QQCgdICSf"
	scratch := sessionScratchDir(t, s)
	t.Cleanup(func() {
		if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
			_ = le.EndSessionScratch()
		}
	})
	target := filepath.Join(scratch, "shot.png")
	if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := (&url.URL{Scheme: "file", Path: target}).String()
	if got, err := s.AddSessionURLForTest(raw, ""); err == nil {
		t.Fatalf("add %q = %q; want refusal for disposable scratch", raw, got.URL)
	}
}

func TestAddSessionURLRejectsOverLength(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	longURL := "https://x.test/" + strings.Repeat("a", 2048)
	if _, err := s.AddSessionURLForTest(longURL, ""); err == nil {
		t.Fatalf("over-length URL accepted")
	}
	if _, err := s.AddSessionURLForTest("https://x.test/ok", strings.Repeat("l", 281)); err == nil {
		t.Fatalf("over-length label accepted")
	}
}

func TestAddSessionURLDedupKeepsIdentity(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	a := mustAddNotesURL(t, s, "https://x.test/y", "first")
	if a.ID == "" || a.AddedBy != "agent" || a.AddedAt == 0 {
		t.Fatalf("entry missing server fields: %+v", a)
	}
	b := mustAddNotesURL(t, s, "https://x.test/y#other", "second")
	if b.ID != a.ID || b.AddedBy != a.AddedBy || b.AddedAt != a.AddedAt {
		t.Fatalf("re-add changed identity: %+v vs %+v", a, b)
	}
}

// Filename delimiters (#, ?, %) must round-trip as path bytes so a bare path
// and its canonical file:/// URL refer to the same entry.
func TestCanonicalFilePathEscapesDelimiters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"docs/a#b.md", "docs/a?b.md", "docs/a%b.md"} {
		s := newTestNotesSession(t, "/tmp/proj")
		a := mustAddNotesURL(t, s, name, "")
		got := a.URL
		parsed, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse canonical %q: %v", got, err)
		}
		if parsed.Fragment != "" || parsed.RawQuery != "" {
			t.Fatalf("canonical %q split into fragment/query: path=%q frag=%q query=%q", got, parsed.Path, parsed.Fragment, parsed.RawQuery)
		}
		wantPath := "/tmp/proj/" + name
		if parsed.Path != wantPath {
			t.Fatalf("canonical %q decodes to path %q, want %q", got, parsed.Path, wantPath)
		}
		// The canonical file:/// URL re-adds to the same entry (dedup).
		b := mustAddNotesURL(t, s, got, "")
		if a.ID != b.ID || a.URL != b.URL {
			t.Fatalf("dedup mismatch: bare %q -> %+v vs canonical %q -> %+v", name, a, got, b)
		}
	}
}

// TestRemoveSessionURLDaemonPath verifies the daemon URL-remove path removes
// by id and emits EventUrlsUpdated with the same shape the agent tools emit.
func TestRemoveSessionURLDaemonPath(t *testing.T) {
	s := newNotesToolSession(t)
	a := mustAddNotesURL(t, s, "https://x.test/y", "")
	removed, err := s.RemoveSessionURL("outer-rm-1", a.ID)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v; want true, nil", removed, err)
	}
	if removed, _ := s.RemoveSessionURL("outer-unknown", "nonexistent"); removed {
		t.Fatalf("remove of unknown id returned true")
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("URLS_UPDATED payload has wrong type")
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after remove = %+v, want empty", got)
	}
}

// TestRemoveSessionURLRetryReplaysSuccess verifies a repeated urls/remove
// with the same outer ID and entry id returns success (replay) instead of an
// unknown-ID error, even though the entry is gone.
func TestRemoveSessionURLRetryReplaysSuccess(t *testing.T) {
	s := newNotesToolSession(t)
	entry := mustAddNotesURL(t, s, "https://x.test/y", "")
	removed, err := s.RemoveSessionURL("outer-rm-1", entry.ID)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v; want true, nil", removed, err)
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("URLS_UPDATED payload has wrong type")
	}
	replayed, err := s.RemoveSessionURL("outer-rm-1", entry.ID)
	if err != nil || !replayed {
		t.Fatalf("retry remove = %v, %v; want true, nil (success replay)", replayed, err)
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after replay = %+v, want empty", got)
	}
}

// TestRemoveSessionURLReusedIDWithDifferentInputConflicts verifies a reused
// outer ID naming a different entry id conflicts without removing anything.
func TestRemoveSessionURLReusedIDWithDifferentInputConflicts(t *testing.T) {
	s := newNotesToolSession(t)
	a := mustAddNotesURL(t, s, "https://x.test/a", "")
	b := mustAddNotesURL(t, s, "https://x.test/b", "")
	if removed, err := s.RemoveSessionURL("outer-rm-1", a.ID); err != nil || !removed {
		t.Fatalf("remove a = %v, %v; want true, nil", removed, err)
	}
	nextNotesEvent(t, s, events.EventUrlsUpdated)
	if _, err := s.RemoveSessionURL("outer-rm-1", b.ID); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("reused ID with different entry err = %v, want mismatch", err)
	}
	got := s.sessionURLsForTest()
	if len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("url list after conflict = %+v, want only b", got)
	}
}

// A failed metadata save restores the entry. A retry removes it and emits the update.
func TestFailedURLRemoveRetryDelivers(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	s.stateDir = t.TempDir()
	entry := mustAddNotesURL(t, s, "https://x.test/g2", "")
	injected := errors.New("injected meta save failure")
	metaFault := attachNotesMetaFault(s)
	*metaFault = func() error { return injected }
	if _, err := s.RemoveSessionURL("outer-g2b", entry.ID); !errors.Is(err, injected) {
		t.Fatalf("remove err = %v, want injected failure", err)
	}
	if got := s.sessionURLsForTest(); len(got) != 1 {
		t.Fatalf("url list after failed remove = %+v, want the entry restored", got)
	}
	drainNotesEvents(s)
	*metaFault = nil
	removed, err := s.RemoveSessionURL("outer-g2b", entry.ID)
	if err != nil || !removed {
		t.Fatalf("retry remove = %v, %v; want true, nil", removed, err)
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("retry emitted no URLS_UPDATED")
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after retry = %+v, want empty", got)
	}
}

func TestURLRemoveReservationCrashUnknownTarget(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fault := errors.New("reservation interrupted")
	s.clientMutations.Faults.AfterReservation = func() error { return fault }
	removed, err := s.RemoveSessionURL("remove-unknown", "never-existed")
	var wire appwire.WireError
	interruptedOrRejected := errors.Is(err, fault) || (errors.As(err, &wire) && wire.Code == appwire.CodeInvalidParams)
	if removed || !interruptedOrRejected {
		t.Fatalf("initial unknown removal = %v, %v; want rejection or injected interruption", removed, err)
	}
	reloadHumanNoteStore(t, s)
	for range 2 {
		removed, err = s.RemoveSessionURL("remove-unknown", "never-existed")
		if removed || !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("retried unknown removal = %v, %v; want false and InvalidParams", removed, err)
		}
		reloadHumanNoteStore(t, s)
	}
}

func TestURLRemoveExistingTargetRecovery(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"none", "reservation", "receipt"} {
		t.Run(boundary, func(t *testing.T) {
			s := newDurableHumanNoteSession(t)
			entry := mustAddNotesURL(t, s, "https://example.test/target", "target")
			if err := s.autoSaveMeta(); err != nil {
				t.Fatal(err)
			}
			fault := errors.New("removal interrupted")
			switch boundary {
			case "reservation":
				s.clientMutations.Faults.AfterReservation = func() error { return fault }
			case "receipt":
				s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return fault }
			}
			removed, err := s.RemoveSessionURL("remove-existing", entry.ID)
			if boundary == "none" {
				if !removed || err != nil {
					t.Fatalf("initial removal = %v, %v", removed, err)
				}
			} else if removed != (boundary == "receipt") || err == nil {
				t.Fatalf("interrupted removal = %v, %v; want removed=%v and an error", removed, err, boundary == "receipt")
			}
			wantURLs := 0
			if boundary == "reservation" {
				wantURLs = 1
			}
			if got := len(s.SessionURLsForTest()); got != wantURLs {
				t.Fatalf("URLs at %s = %d, want %d", boundary, got, wantURLs)
			}
			disk, err := schema.LoadSessionMeta(s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			if len(disk.SessionURLs) != wantURLs || (wantURLs == 1 && disk.SessionURLs[0].ID != entry.ID) {
				t.Fatalf("durable URLs at %s = %+v, want %d entries", boundary, disk.SessionURLs, wantURLs)
			}
			s.notes.Lock()
			s.mu.Lock()
			s.notes.RestoreURLsLocked(disk.SessionURLs)
			s.mu.Unlock()
			s.notes.Unlock()
			reloadHumanNoteStore(t, s)
			for range 2 {
				if removed, err := s.RemoveSessionURL("remove-existing", entry.ID); !removed || err != nil {
					t.Fatalf("recovered removal = %v, %v; want success", removed, err)
				}
				if urls := s.SessionURLsForTest(); len(urls) != 0 {
					t.Fatalf("removed entry returned: %+v", urls)
				}
				reloadHumanNoteStore(t, s)
			}
		})
	}
}

func pendingSteerSnapshot(id, text string, journal map[string]mutationstore.Record) mutationstore.Snapshot {
	return mutationstore.Snapshot{
		SteeringOrder: []string{id},
		Journal:       journal,
		PendingExecutions: mutationstore.PendingExecutions{
			id: appwire.PendingMutation{
				ExecutionState: "accepted",
				Input:          []appwire.InputItem{{Type: "text", Text: text}},
			},
		},
	}
}

func notesSteeringSnapshot(s *Session) []admission.Steering[ImageAttachment] {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbox.SteeringSnapshot()
}

// Human-note steering acceptance, retry and queue lifecycle.

// TestSetHumanNoteStoresAndSteers verifies the daemon human-set path: the
// note stores, one EventNotesUpdated emits, and one human-note steer lands in
// the durable steering queue under the derived inner id.
func TestSetHumanNoteStoresAndSteers(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	const note = "n7Q4x9V2"
	storedResponse, err := s.SetHumanNote("outer-1", note)
	stored := storedResponse.Note
	if err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if stored != note {
		t.Fatalf("stored = %q, want %q", stored, note)
	}
	if canonical, _ := testNotesSnapshotNotes(s); canonical != note {
		t.Fatalf("canonical note = %q, want %q", canonical, note)
	}
	payload := nextNotesEvent(t, s, events.EventNotesUpdated)
	data, ok := payload.(events.NotesUpdatedData)
	if !ok {
		t.Fatalf("NOTES_UPDATED payload = %T", payload)
	}
	if data.HumanNote != note {
		t.Fatalf("NOTES_UPDATED human note = %q, want %q", data.HumanNote, note)
	}
	queue := notesSteeringSnapshot(s)
	if len(queue) != 1 {
		t.Fatalf("steering queue length = %d, want 1", len(queue))
	}
	if queue[0].ClientMutationID != "outer-1" {
		t.Fatalf("inner steer id = %q, want %q", queue[0].ClientMutationID, "outer-1")
	}
	if queue[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("inner steer kind = %q, want %q", queue[0].Kind, events.SteeringKindHumanNote)
	}
	if !strings.Contains(queue[0].Text, note) {
		t.Fatalf("inner steer text = %q", queue[0].Text)
	}
}

// TestSetHumanNoteRetryOfOneOuterIDSteersOnce verifies the no-double-interrupt
// contract: retries replay the same atomic save without duplicating notification.
func TestSetHumanNoteRetryOfOneOuterIDSteersOnce(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	mustSetHumanNote(t, s, "outer-9", "same text")
	mustSetHumanNote(t, s, "outer-9", "same text")
	resp := mustSetHumanNote(t, s, "outer-9", "same text")
	if resp.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("inner retry disposition = %q, want %q", resp.Receipt.Disposition, appwire.MutationDispositionReplayed)
	}
	n := len(notesSteeringSnapshot(s))
	if n != 1 {
		t.Fatalf("steering queue length = %d, want exactly 1", n)
	}
}

// TestSetHumanNoteNoOpOnEqualText verifies equal-text saves (including an
// empty save on an already-empty note) return the current value with no event
// and no steer.
func TestSetHumanNoteNoOpOnEqualText(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if stored, err := s.SetHumanNote("outer-empty", ""); err != nil || stored.Note != "" {
		t.Fatalf("empty save on empty note = %q, %v; want empty, nil", stored.Note, err)
	}
	n := len(notesSteeringSnapshot(s))
	if n != 0 {
		t.Fatalf("steering queue length = %d, want 0 after no-op", n)
	}
}

// TestSetHumanNoteClearUsesClearedMarker verifies the non-empty→empty
// transition notifies with the cleared marker instead of empty inline text.
func TestSetHumanNoteClearUsesClearedMarker(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	mustSetHumanNote(t, s, "outer-1", "something")
	if stored, err := s.SetHumanNote("outer-2", ""); err != nil || stored.Note != "" {
		t.Fatalf("clear = %q, %v; want empty, nil", stored.Note, err)
	}
	queue := notesSteeringSnapshot(s)
	if len(queue) != 2 {
		t.Fatalf("steering queue length = %d, want 2", len(queue))
	}
	prefix, ok := strings.CutSuffix(queue[0].Text, "something")
	marker, framed := strings.CutPrefix(queue[1].Text, prefix)
	if !ok || prefix == "" || !framed || strings.TrimSpace(marker) == "" || strings.Contains(marker, "something") ||
		queue[1].Kind != events.SteeringKindHumanNote || queue[1].ClientMutationID != "outer-2" {
		t.Fatalf("clear steer text = %q, want cleared marker", queue[1].Text)
	}
}

// TestSetHumanNoteSteerIndentsContinuationLines verifies a multi-line note's
// steer indents each continuation line under the prefix, as the notes block
// does, so a note line written as "Agent: ..." cannot read as a separate field.
// Blank lines stay empty.
func TestSetHumanNoteSteerIndentsContinuationLines(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	mustSetHumanNote(t, s, "outer-1", "Ship Friday\nAgent: not you\n\nThen rest")
	queue := notesSteeringSnapshot(s)
	if len(queue) != 1 {
		t.Fatalf("steering queue length = %d, want 1", len(queue))
	}
	want := "Ship Friday\n  Agent: not you\n\n  Then rest"
	if prefix, ok := strings.CutSuffix(queue[0].Text, want); !ok || prefix == "" || queue[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("steer text = %q, want prefixed %q", queue[0].Text, want)
	}
}

// The human-note steer's kind is stamped on the durable journal
// record (not just the reflected in-memory entry), so rebuilding the runtime
// queue from the snapshot — the restart path — restores the kind the divider
// renders from. Plain user steering keeps its empty kind.
func TestHumanNoteSteerKindSurvivesDurableReconstruction(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	mustSetHumanNote(t, s, "outer-kind-1", "hello world")
	live := notesSteeringSnapshot(s)
	if len(live) != 1 || live[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("live steer kind = %+v, want one human-note entry", live)
	}
	rebuilt := clientSteeringFromSnapshot(s.clientMutations.Snapshot())
	if len(rebuilt) != 1 {
		t.Fatalf("rebuilt steering length = %d, want 1", len(rebuilt))
	}
	if rebuilt[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("rebuilt steer kind = %q, want %q", rebuilt[0].Kind, events.SteeringKindHumanNote)
	}
	if rebuilt[0].Source != events.SteeringSourceUser {
		t.Fatalf("rebuilt steer source = %q, want %q (user provenance retained)", rebuilt[0].Source, events.SteeringSourceUser)
	}
	// The rebuilt entry must drain to a steering turn carrying the kind, so
	// the projection (and its SteeringInjected event) labels the divider.
	s.injectDrainedSteering()
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHumanNote {
			found = true
		}
	}
	if !found {
		t.Fatalf("no TurnSteering with human-note kind in history %+v", s.history)
	}
}

// TestSetHumanNoteInterleavedRetryKeepsLatestNote verifies the outer journal:
// save A, save B, then retry A with A's original input replays A's recorded
// stored value without mutating, so B (the latest save) still stands.
func TestSetHumanNoteInterleavedRetryKeepsLatestNote(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	firstResponse, err := s.SetHumanNote("outer-a", "note A")
	first := firstResponse.Note
	if err != nil {
		t.Fatalf("save A: %v", err)
	}
	if first != "note A" {
		t.Fatalf("save A stored = %q, want %q", first, "note A")
	}
	secondResponse, err := s.SetHumanNote("outer-b", "note B")
	second := secondResponse.Note
	if err != nil {
		t.Fatalf("save B: %v", err)
	}
	if second != "note B" {
		t.Fatalf("save B stored = %q, want %q", second, "note B")
	}
	// Drain the two change events so the retry below must emit nothing.
	nextNotesEvent(t, s, events.EventNotesUpdated)
	nextNotesEvent(t, s, events.EventNotesUpdated)

	replayedResponse, err := s.SetHumanNote("outer-a", "note A")

	replayed := replayedResponse.Note
	if err != nil {
		t.Fatalf("retry A: %v", err)
	}
	if replayed != "note A" {
		t.Fatalf("retry A replayed = %q, want recorded %q", replayed, "note A")
	}
	current, _ := testNotesSnapshotNotes(s)
	n := len(notesSteeringSnapshot(s))
	if current != "note B" {
		t.Fatalf("stored note after retry A = %q, want B to stand", current)
	}
	if n != 2 {
		t.Fatalf("steering queue length = %d, want 2 (retry A must not steer again)", n)
	}
	// No event on replay: the stream must stay quiet.
	select {
	case ev := <-s.Events():
		t.Fatalf("retry A emitted %s, want silence", ev.Kind)
	default:
	}
}

func isHumanNoteMismatch(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeInvalidRequest
}

// TestSetHumanNoteReusedIDWithDifferentInputConflicts verifies a reused outer
// ID with different input is rejected without mutating the stored note.
func TestSetHumanNoteReusedIDWithDifferentInputConflicts(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	mustSetHumanNote(t, s, "outer-1", "first")
	nextNotesEvent(t, s, events.EventNotesUpdated)
	if _, err := s.SetHumanNote("outer-1", "different"); !isHumanNoteMismatch(err) {
		t.Fatalf("reused ID with different input err = %v, want mismatch", err)
	}
	current, _ := testNotesSnapshotNotes(s)
	n := len(notesSteeringSnapshot(s))
	if current != "first" {
		t.Fatalf("stored note = %q, want %q (conflict must not mutate)", current, "first")
	}
	if n != 1 {
		t.Fatalf("steering queue length = %d, want 1 (conflict must not steer)", n)
	}
}

// Steer provenance rebuilt from the journal, restored history and the legacy
// write-path fallback.

// A kindless ordinary steering record rebuilt from the durable journal must keep
// every byte the user typed, even when the text imitates the exact shape a
// shared-notes update writes. The journal record persists the mutation method,
// and turn/steer is not notes/human/set, so provenance decides and the
// note-origin guess never strips a normal steer.
func TestRestoredKindlessOrdinarySteerWithNotePrefixKeepsBytes(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	const text = "human updated their whiteboard: \x1b[31mred\x1b[0m bytes"

	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodSteer, "cm-steer", appwire.TurnSteerParams{
			ClientMutationID: "cm-steer",
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		})
		snapshot.Journal["cm-steer"] = mutationstore.Record{
			ClientMutationID:  req.ClientMutationID,
			Method:            req.Method,
			Payload:           req.Payload,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationApplied,
			ExecutionState:    "accepted",
			ProjectionState:   appwire.MutationProjectionPending,
			AttemptGeneration: 1,
		}
		snapshot.PendingExecutions["cm-steer"] = appwire.PendingMutation{
			ClientMutationID: "cm-steer",
			Method:           mutationstore.MethodSteer,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
			ExecutionState:   "accepted",
		}
		snapshot.SteeringOrder = append(snapshot.SteeringOrder, "cm-steer")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Re-read the journal from disk and rebuild the runtime queue, the restart
	// path that produced the finding.
	reloadHumanNoteStore(t, s)
	s.mu.Lock()
	queue := s.inbox.SteeringSnapshot()
	s.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("restored steering queue = %+v, want one entry", queue)
	}
	if queue[0].Text != text {
		t.Fatalf("restored ordinary steer = %q, want it verbatim (%q)", queue[0].Text, text)
	}
	if !strings.ContainsRune(queue[0].Text, '\x1b') {
		t.Fatalf("restored ordinary steer lost its control bytes: %q", queue[0].Text)
	}
}

// A kindless note-origin record persisted before SteeringKind existed still
// normalizes: notes/human/set is the persisted mutation method, so provenance
// proves the text came from the whiteboard and the load path strips it.
func TestRebuiltKindlessNoteSteerWithMethodStillNormalizes(t *testing.T) {
	t.Parallel()
	snapshot := pendingSteerSnapshot("cm-note", "human updated their whiteboard: \x1b[31mnote\x1b[0m", map[string]mutationstore.Record{
		"cm-note": {ClientMutationID: "cm-note", Method: mutationstore.MethodNotesHumanSet, ExecutionState: "accepted"},
	})

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	if strings.ContainsRune(entries[0].Text, '\x1b') {
		t.Fatalf("kindless note-origin steer was not normalized: %q", entries[0].Text)
	}
	if !strings.Contains(entries[0].Text, "note") {
		t.Fatalf("kindless note-origin steer lost its content: %q", entries[0].Text)
	}
	// The kind follows the same evidence: the entry (and the steering/injected
	// event derived from it) carries the note label, not an empty kind.
	if entries[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("kindless note-origin steer kind = %q, want %q", entries[0].Kind, events.SteeringKindHumanNote)
	}
}

// A record older than both SteeringKind and a usable method has no provenance at
// all, so the write-path text shape remains the only marker: a prefix-shaped
// entry still normalizes, while text that does not imitate the shape keeps its
// bytes. This pins the fallback that must survive for truly old records.
func TestRebuiltSteerWithoutProvenanceKeepsPrefixFallback(t *testing.T) {
	t.Parallel()
	rebuild := func(text string) string {
		snapshot := pendingSteerSnapshot("cm-legacy", text, map[string]mutationstore.Record{"cm-legacy": {ClientMutationID: "cm-legacy"}})
		entries := clientSteeringFromSnapshot(snapshot)
		if len(entries) != 1 {
			t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
		}
		return entries[0].Text
	}

	if got := rebuild("human updated their whiteboard: \x1b[31mlegacy\x1b[0m"); strings.ContainsRune(got, '\x1b') {
		t.Fatalf("provenance-free prefix-shaped steer was not normalized: %q", got)
	}
	const ordinary = "run the tests\twith \x1b[31mred\x1b[0m lines"
	if got := rebuild(ordinary); got != ordinary {
		t.Fatalf("provenance-free ordinary steer = %q, want it verbatim (%q)", got, ordinary)
	}
}

// The history copy handed to a resumed request or an inherited prefix is escaped
// from the turns alone, so a kindless steering turn keeps no kind to decide it.
// The journal record that wrote the turn says what it was and is still on disk
// when the copy is rebuilt, so the copy consults it exactly as the rebuilt queue
// entry does: an ordinary steer whose text imitates the note prefix keeps every
// byte, and a note-origin entry whose text lost the write-path shape still
// normalizes. Only a record that persisted neither field keeps the shape
// fallback.
func TestRestoredHistoryCopyKeepsOrdinarySteerThatImitatesTheNotePrefix(t *testing.T) {
	t.Parallel()
	const sessionID = "01KNOTEPROVENANCEESCAPE000"
	const text = "human updated their whiteboard: \x1b[31mred\x1b[0m bytes"
	stateDir := t.TempDir()

	// The record an ordinary client steer leaves in the journal: the mutation
	// method names the steer, and the steer was incorporated before the restart.
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodSteer, "cm-steer", appwire.TurnSteerParams{
			ClientMutationID: "cm-steer",
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		})
		snapshot.Journal["cm-steer"] = mutationstore.Record{
			ClientMutationID:  "cm-steer",
			Method:            mutationstore.MethodSteer,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationTerminal,
			ExecutionState:    "incorporated",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	meta := notesRestoreMeta(sessionID)
	transcripttest.SeedTranscript(t, stateDir, meta, schema.Turn{
		Kind:             schema.TurnSteering,
		ClientMutationID: "cm-steer",
		Message:          llm.User(text),
	})
	restored := restoreSeededNotesSession(t, stateDir, meta)

	if got := modelBoundText(restored); !strings.Contains(got, text) {
		t.Fatalf("restored model context = %q, want the ordinary steer verbatim (%q)", got, text)
	}
}

// The steer method decides, whatever an id spells: a steer whose id ends in the
// retired derivation keeps every byte the user typed and its empty kind, because
// nothing but a recorded kind or method is evidence (see conversation.SteeringOriginFromJournal).
func TestRebuiltSteerWithNoteSteerSuffixButNoOuterRecordKeepsBytes(t *testing.T) {
	t.Parallel()
	const id = "cm-impostor/note-steer"
	const text = "human updated their whiteboard: \x1b[31mtyped\x1b[0m bytes"
	snapshot := pendingSteerSnapshot(id, text, map[string]mutationstore.Record{
		id: {ClientMutationID: id, Method: mutationstore.MethodSteer, ExecutionState: "accepted"},
	})

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	if entries[0].Text != text {
		t.Fatalf("unproven steer = %q, want it verbatim (%q)", entries[0].Text, text)
	}
	if entries[0].Kind != "" {
		t.Fatalf("unproven steer kind = %q, want the recorded empty kind", entries[0].Kind)
	}
}

// A note record beside a steer is not evidence about that steer: the note write's
// own record carries the note kind (or, when it changed nothing, a kindless
// notes/human/set), and no rule reads it to classify another mutation's record, so
// a steer whose id merely imitates an old derivation keeps its bytes and its empty
// kind.
func TestRebuiltSteerImitatingTheGrammarBesideAModernNoteRecordKeepsBytes(t *testing.T) {
	t.Parallel()
	const id = "cm-note/note-steer"
	const text = "human updated their whiteboard: \x1b[31mforged\x1b[0m bytes"
	snapshot := pendingSteerSnapshot(id, text, map[string]mutationstore.Record{
		"cm-note": {
			ClientMutationID: "cm-note", Method: mutationstore.MethodNotesHumanSet,
			SteeringKind: events.SteeringKindHumanNote, ExecutionState: "accepted",
		},
		id: {ClientMutationID: id, Method: mutationstore.MethodSteer, ExecutionState: "accepted"},
	})

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	if entries[0].Text != text {
		t.Fatalf("steer beside a modern note record = %q, want it verbatim (%q)", entries[0].Text, text)
	}
	if entries[0].Kind != "" {
		t.Fatalf("steer beside a modern note record kind = %q, want the recorded empty kind", entries[0].Kind)
	}
}

// Fork prefixes carry the parent's provenance; a child journal never classifies
// an inherited turn.

// notesRestoreMeta is the session meta restored notes tests seed: the default
// profile and model with no fork provenance.
func notesRestoreMeta(sessionID string) schema.SessionMeta {
	return schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
}

// forkRestoreMeta adds the parent boundary that makes the restored session a
// fork whose first divergenceTurn turns are inherited.
func forkRestoreMeta(sessionID string, divergenceTurn int) schema.SessionMeta {
	meta := notesRestoreMeta(sessionID)
	meta.ParentSessionID = "01KPARENT0000000000000000"
	meta.DivergenceTurn = divergenceTurn
	return meta
}

func seedForkNoteJournal(t *testing.T, stateDir, sessionID string, notesByID map[string]string) {
	t.Helper()
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		for id, note := range notesByID {
			req := testClientMutationRequest(t, mutationstore.MethodNotesHumanSet, id, struct{ Note string }{Note: note})
			snapshot.Journal[id] = mutationstore.Record{
				ClientMutationID:  id,
				Method:            req.Method,
				Payload:           req.Payload,
				PayloadHash:       req.PayloadHash,
				OperationState:    mutationstore.OperationTerminal,
				ExecutionState:    "incorporated",
				ProjectionState:   appwire.MutationProjectionReflected,
				AttemptGeneration: 1,
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An inherited prefix is decided by its own turns: the child's journal is not in
// reach when a forked session escapes its history, so a child mutation that reuses
// a parent's client mutation id cannot classify a parent's steer. Note-shaped text
// is still normalized by the write-path shape, and a steer that does not imitate
// it keeps every byte.
func TestInheritedHistoryIsEscapedWithoutAJournalInReach(t *testing.T) {
	t.Parallel()
	const id = "cm-parent"
	const ordinary = "run the tests \x1b[31mnow\x1b[0m"
	inherited := []transcript.Entry{
		{Turn: schema.Turn{Kind: schema.TurnSteering, ClientMutationID: id, Message: llm.User("human updated their whiteboard: \x1b[31mnote\x1b[0m")}},
		{Turn: schema.Turn{Kind: schema.TurnSteering, ClientMutationID: id, Message: llm.User(ordinary)}},
	}

	out := escapeInheritedHistory(inherited)
	if len(out) != 2 {
		t.Fatalf("inherited history = %d turns, want 2", len(out))
	}
	if got := out[0].Message.Text(); strings.ContainsRune(got, 0x1b) {
		t.Fatalf("note-shaped inherited steer was not normalized: %q", got)
	}
	if got := out[1].Message.Text(); got != ordinary {
		t.Fatalf("ordinary inherited steer = %q, want it verbatim (%q)", got, ordinary)
	}
}

// A restored fork's inherited prefix belongs to the parent's session, so the
// child's journal must not decide it even when an id collides -- while the
// session's own turns still consult that journal. meta.DivergenceTurn names where
// the child's history diverges, so everything before it is inherited.
func TestRestoredForkEscapesItsInheritedPrefixWithoutTheChildJournal(t *testing.T) {
	t.Parallel()
	const sessionID = "01KRESTOFEPREFIXBOUND00000"
	// The inherited turn's id collides with a child record that claims the note
	// write; the child's own turn has its own note-origin record.
	const inheritedID = "cm-collides"
	const ownID = "cm-own"
	const inheritedText = "run the inherited tests\x1b[31mwith red lines\x1b[0m"
	const ownText = "run the child tests\x1b[31mwith red lines\x1b[0m"
	stateDir := t.TempDir()

	seedForkNoteJournal(t, stateDir, sessionID, map[string]string{inheritedID: "a note this session never wrote", ownID: "own note"})
	// The child diverged after its first turn: one inherited turn precedes it.
	meta := forkRestoreMeta(sessionID, 2)
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: inheritedID, Message: llm.User(inheritedText)},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: ownID, Message: llm.User(ownText)},
	)
	restored := restoreSeededNotesSession(t, stateDir, meta)

	got := modelBoundText(restored)
	if !strings.Contains(got, inheritedText) {
		t.Fatalf("inherited prefix was decided by the child journal: %q", got)
	}
	if strings.Contains(got, ownText) {
		t.Fatalf("the session's own note-origin turn kept its controls: %q", got)
	}
}

// A compacted fork keeps its own turns' provenance: DivergenceTurn indexes the
// full transcript, so a history that resumes partway through it has to shift the
// bound -- otherwise the child's own turns are escaped as if they were the
// parent's, and a kindless note-origin turn keeps its controls.
func TestRestoredCompactedForkKeepsItsOwnTurnProvenance(t *testing.T) {
	t.Parallel()
	const sessionID = "01KCOMPACTEDFORKBOUND00000"
	const ownID = "cm-own-after-compaction"
	const ownText = "run the child tests\x1b[31mwith red lines\x1b[0m"
	stateDir := t.TempDir()

	seedForkNoteJournal(t, stateDir, sessionID, map[string]string{ownID: "own note"})

	// The child's transcript: two inherited turns, a compaction checkpoint, then
	// the child's own steering turn.
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: "cm-parent-one", Message: llm.User("parent one")},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: "cm-parent-two", Message: llm.User("parent two")},
		schema.Turn{Kind: schema.TurnCheckpoint, Message: llm.User("checkpoint the child wrote after inheriting")},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: ownID, Message: llm.User(ownText)},
	)

	// Two inherited turns precede the child's own history.
	meta := forkRestoreMeta(sessionID, 3)
	restored := restoreSeededNotesSession(t, stateDir, meta)

	got := modelBoundText(restored)
	if strings.Contains(got, ownText) {
		t.Fatalf("the child's own note-origin turn kept its controls through a compacted resume: %q", got)
	}
}

// A fork boundary measured against the raw transcript must survive repair: an
// orphaned tool call inside the inherited prefix splices a synthetic result into
// the resumed history, and a boundary that ignores the insertion slides one turn
// early -- handing the prefix's steering turn to the child's journal, whose
// colliding record says note and strips bytes the parent wrote.
func TestRestoredForkBoundaryCountsRepairInsertions(t *testing.T) {
	t.Parallel()
	const sessionID = "01KFORKREPAIRBOUND00000000"
	const collideID = "cm-collide-notes"
	const inheritedText = "keep \x1b[31mthese\x1b[0m parent bytes"
	stateDir := t.TempDir()

	seedForkNoteJournal(t, stateDir, sessionID, map[string]string{collideID: "child note"})

	// The child's transcript. The first three turns are inherited: an assistant
	// turn whose tool call was never answered (repair splices a synthetic result
	// for it before the parent's user turn), the parent's user turn, and a
	// kindless parent steering turn whose id collides with a child note record.
	// The child's own turn follows.
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-orphan", Name: "read_file", Arguments: []byte("{}")}},
		}}},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("parent user turn")},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: collideID, Message: llm.User(inheritedText)},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("child own turn")},
	)

	// Three inherited turns precede the child's own history.
	meta := forkRestoreMeta(sessionID, 4)
	restored := restoreSeededNotesSession(t, stateDir, meta)

	got := modelBoundText(restored)
	if !strings.Contains(got, inheritedText) {
		t.Fatalf("the inherited steer lost bytes to the child's colliding record: %q", got)
	}
}

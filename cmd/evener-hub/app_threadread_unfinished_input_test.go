package hub

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
)

// unfinishedInputFixture is what a daemon killed after it accepted a message
// and a queued follow-up, and before it recorded either, leaves on disk.
type unfinishedInputFixture struct {
	t        *testing.T
	root     string
	stateDir string
	runDir   string
	meta     schema.SessionMeta
	// prober answers for the daemons whose files stand in runDir.
	prober hubcore.Prober
}

const (
	unfinishedStartID = "unfinished-start"
	unfinishedQueueID = "unfinished-queue"
)

func newUnfinishedInputFixture(t *testing.T) *unfinishedInputFixture {
	t.Helper()
	const project = "project-unfinished-0000000000"
	running := t.TempDir()
	sess, err := agent.NewSession(
		llm.NewClient(),
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		agent.SessionConfig{StateDir: filepath.Join(running, "projects", project), Sandbox: "off"},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	ref := localAppRef(sess.ID())
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		Ref: ref, ClientMutationID: unfinishedStartID, Input: []appwire.InputItem{{Type: "text", Text: "accepted message"}},
	}); err != nil {
		t.Fatalf("accept start: %v", err)
	}
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref: ref, ClientMutationID: unfinishedQueueID, Input: []appwire.InputItem{{Type: "text", Text: "queued message"}},
	}); err != nil {
		t.Fatalf("accept queue: %v", err)
	}
	// The files as they are now are the ones a kill leaves: closing the
	// session would settle it first.
	crashed := t.TempDir()
	if err := os.CopyFS(crashed, os.DirFS(running)); err != nil {
		t.Fatal(err)
	}
	return &unfinishedInputFixture{
		t: t, root: crashed, stateDir: filepath.Join(crashed, "projects", project), runDir: t.TempDir(), meta: sess.Meta(),
		prober: fakeProber{shouldFail: true},
	}
}

func (f *unfinishedInputFixture) journalPath() string {
	return filepath.Join(f.stateDir, "mutations", f.meta.ID+".json")
}

// read is a fresh client's subscribing read of the saved session.
func (f *unfinishedInputFixture) read() appwire.Thread {
	f.t.Helper()
	indexPastTranscriptForTest(f.t, f.stateDir, f.meta.ID)
	roster := hubcore.NewRoster(f.runDir, f.prober)
	roster.Refresh()
	cfg := hubcore.WebConfig{
		Past:   newRebuiltPastIndex(f.t, filepath.Join(f.root, "projects", "*")),
		Roster: roster,
		RunDir: f.runDir,
	}
	response := dispatchColdThreadRead(f.t, cfg, newExitedLocalRegistry(), appwire.ThreadReadParams{
		Ref: localAppRef(f.meta.ID), IncludeTurns: true, ItemLimit: 40,
	})
	return response.Thread
}

func pendingMutationIDs(thread appwire.Thread) []string {
	var ids []string
	for _, pending := range thread.Evener.PendingMutations {
		ids = append(ids, pending.ClientMutationID)
	}
	return ids
}

func recordedMutationIDs(thread appwire.Thread) []string {
	var ids []string
	for _, item := range flattenTestItems(thread.Turns) {
		if item.ClientMutationID != "" {
			ids = append(ids, item.ClientMutationID)
		}
	}
	return ids
}

// The journal is the only place a killed daemon's accepted input still exists,
// so a cold read has to report it, or the person types the message again and it
// runs twice. Once a resumed daemon has recorded it, the transcript is its one
// representation.
func TestColdReadReportsAcceptedInputUntilTheResumedSessionRecordsIt(t *testing.T) {
	f := newUnfinishedInputFixture(t)
	journal, err := os.ReadFile(f.journalPath())
	if err != nil {
		t.Fatal(err)
	}

	waiting := f.read()
	if got, want := pendingMutationIDs(waiting), []string{unfinishedStartID, unfinishedQueueID}; !slices.Equal(got, want) {
		t.Fatalf("cold read pending mutations = %q, want %q", got, want)
	}
	if got, want := waiting.Evener.Queue.ClientMutationIDs, []string{unfinishedQueueID}; !slices.Equal(got, want) {
		t.Errorf("cold read queue = %q, want %q", got, want)
	}
	if waiting.Evener.WaitingInputUnknown {
		t.Error("cold read says its waiting input is unknown although it names it")
	}
	if got := recordedMutationIDs(waiting); len(got) != 0 {
		t.Errorf("cold read records %q before anything ran", got)
	}
	if after, err := os.ReadFile(f.journalPath()); err != nil || !bytes.Equal(after, journal) {
		t.Errorf("cold read changed the journal (err %v)", err)
	}

	client := llm.NewClient()
	client.Register(&idempotencyTurnAdapter{})
	client.Register(&retirementNamerAdapter{})
	resumed, err := agent.RestoreSessionFromMetaWithConfig(
		client,
		provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), retirementNamerProvider+"/namer"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		f.meta,
		agent.RestoreSessionConfig{StateDir: f.stateDir},
	)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer resumed.Close()
	if _, ran, err := resumed.ProcessClientMutationStart(t.Context(), nil); err != nil || !ran {
		t.Fatalf("resumed start: ran=%v err=%v", ran, err)
	}
	for ran := true; ran; {
		if _, ran, err = resumed.ProcessPendingUserInput(t.Context(), nil); err != nil {
			t.Fatalf("resumed queue: %v", err)
		}
	}
	resumed.Close()

	settled := f.read()
	if got := pendingMutationIDs(settled); len(got) != 0 || settled.Evener.Queue.Depth != 0 {
		t.Errorf("after the resumed run: pending %q and queue depth %d, want neither", got, settled.Evener.Queue.Depth)
	}
	if got, want := recordedMutationIDs(settled), []string{unfinishedStartID, unfinishedQueueID}; !slices.Equal(got, want) {
		t.Errorf("after the resumed run the transcript records %q, want each message once: %q", got, want)
	}
}

// A running daemon answers for its own input. A saved read made while it
// cannot be reached must not answer from the file it is changing.
func TestSavedReadLeavesARunningDaemonsInputToIt(t *testing.T) {
	f := newUnfinishedInputFixture(t)
	writeRendezvous(t, f.runDir, localEntry("http://127.0.0.1:1", f.meta.ID))
	f.prober = fakeProber{sessionID: f.meta.ID, status: appwire.ThreadStatusActive}
	thread := f.read()
	if got := pendingMutationIDs(thread); len(got) != 0 || thread.Evener.Queue.Depth != 0 {
		t.Fatalf("saved read of a running session reports pending %q and queue depth %d, want neither", got, thread.Evener.Queue.Depth)
	}
	if !thread.Evener.WaitingInputUnknown {
		t.Error("saved read of a running session passes for an answer about its waiting input")
	}
}

// The journal is one part of a saved session. Damage to it costs the waiting
// input and nothing else.
func TestColdReadServesTheSessionWhenItsJournalCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		damage  func(path string) error
		unknown bool
	}{
		// A session without a journal never accepted input, so it owes none.
		{"missing", os.Remove, false},
		{"torn", func(path string) error { return os.Truncate(path, 40) }, true},
		{"another version", func(path string) error {
			return os.WriteFile(path, []byte(`{"version":99,"session_id":"other","inputs":[]}`), 0o600)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnfinishedInputFixture(t)
			if err := tc.damage(f.journalPath()); err != nil {
				t.Fatal(err)
			}
			thread := f.read()
			if thread.ID != f.meta.ID || thread.Status.Type != appwire.ThreadStatusNotLoaded {
				t.Errorf("cold read = %q in status %q, want session %q saved", thread.ID, thread.Status.Type, f.meta.ID)
			}
			if got := pendingMutationIDs(thread); len(got) != 0 {
				t.Errorf("cold read pending mutations = %q from an unreadable journal", got)
			}
			if got := thread.Evener.WaitingInputUnknown; got != tc.unknown {
				t.Errorf("cold read says its waiting input is unknown = %v, want %v", got, tc.unknown)
			}
		})
	}
}

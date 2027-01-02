package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// gatedSummarizer answers the compaction summarizer once released, or with the
// call's context error when that context ends first.
type gatedSummarizer struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (g *gatedSummarizer) Name() string { return "gated-summarizer" }

func (g *gatedSummarizer) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	g.calls.Add(1)
	g.entered <- struct{}{}
	select {
	case <-g.release:
		return llm.Response{Provider: g.Name(), Model: req.Model, Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\ndone\n[END SUMMARY]")}, nil
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
}

func (g *gatedSummarizer) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func newGatedCompactionSession(t *testing.T, opts ...sessionOpt) (*Session, *gatedSummarizer) {
	t.Helper()
	summarizer := &gatedSummarizer{entered: make(chan struct{}, 8), release: make(chan struct{})}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai"))
	client.Register(summarizer)
	s := newSession(t, append(opts, withClient(client), withStateDir(t.TempDir()),
		withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), summarizer.Name()+"/model")))...)
	seedNumberedSessionHistory(t, s, 12)
	return s, summarizer
}

// awaitValue receives from ch, failing the test when nothing ever arrives.
func awaitValue[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-tripwireCtx(t).Done():
		t.Fatalf("never happened: %s", what)
		panic("unreachable")
	}
}

func holdsSummary(t *testing.T, s *Session) bool {
	t.Helper()
	return slices.ContainsFunc(currentHistory(t, s), func(turn schema.Turn) bool { return turn.Kind == schema.TurnSummary })
}

// A request is answered while its compaction runs, and the thread is reported as
// compacting by then. A session has at most one requested compaction at a time.
func TestCompactionRequestIsAnsweredWhileItRuns(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	reports := make(chan bool, 4)
	s.SetCompactionRunningFunc(func(on bool) { reports <- on })

	// The summary is held until both requests are answered.
	answers := make(chan [2]error, 1)
	go func() { answers <- [2]error{s.RequestCompaction(), s.RequestCompaction()} }()
	for i, err := range awaitValue(t, answers, "the answers to both requests") {
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	select {
	case on := <-reports:
		if !on {
			t.Fatal("the compaction reported itself ended before it ran")
		}
	default:
		t.Fatal("the request was answered before the compaction was reported")
	}
	awaitValue(t, summarizer.entered, "the summarizer call")
	// The session names itself from a landed summary over the same route, so the
	// calls are counted while the summary is still being written.
	if calls := summarizer.calls.Load(); calls != 1 {
		t.Errorf("two requests made %d summarizer calls, want 1", calls)
	}

	close(summarizer.release)
	if awaitValue(t, reports, "the end report") {
		t.Fatal("the compaction reported a second start")
	}
	if !holdsSummary(t, s) {
		t.Fatal("the compaction did not land")
	}
}

// The answer came before the outcome, so every client of the session learns of a
// failure, once.
func TestRequestedCompactionFailureIsPublishedOnce(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	warnings, drained := 0, make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if _, ok := ev.Data.(events.WarningData); ok {
			warnings++
		}
	}, func() { close(drained) })
	for range 2 {
		if err := s.RequestCompaction(); err != nil {
			t.Fatal(err)
		}
	}
	awaitValue(t, summarizer.entered, "the summarizer call")
	// A transcript that takes no entry refuses the finished fold.
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	running := s.requestedCompaction
	s.mu.Unlock()
	close(summarizer.release)
	awaitValue(t, running.done, "the end of the compaction")
	if holdsSummary(t, s) {
		t.Fatal("the refused compaction landed")
	}
	s.Close()
	awaitValue(t, drained, "the last event")
	if warnings != 1 {
		t.Errorf("the failure was published %d times, want 1", warnings)
	}
}

// A request that cannot start one says so itself, and nothing starts.
func TestCompactionRequestRefusal(t *testing.T) {
	t.Parallel()
	asking := newSession(t, withAdapter(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	})))
	runAskRound(t, asking)
	closed, _ := newGatedCompactionSession(t)
	closed.Close()
	for name, s := range map[string]*Session{"a pending question": asking, "a closed session": closed} {
		s.SetCompactionRunningFunc(func(bool) { t.Errorf("a compaction ran with %s", name) })
		if err := s.RequestCompaction(); err == nil {
			t.Errorf("a request was accepted with %s", name)
		}
	}
}

// Stop, Clear and Close each end a requested compaction, leave the history as it
// was, publish no failure of it, and return only once nothing of it runs.
func TestStopAndCloseEndARequestedCompaction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *Session)
	}{
		{"stop", func(t *testing.T, s *Session) {
			cancelled := false
			if _, err := s.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() { cancelled = true }); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if !cancelled {
				t.Error("Stop left the turn runner alone")
			}
		}},
		{"close", func(_ *testing.T, s *Session) { s.Close() }},
		{"clear", func(_ *testing.T, s *Session) { s.CloseWithReason("clear") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, summarizer := newGatedCompactionSession(t)
			before := len(currentHistory(t, s))
			var mu sync.Mutex
			var reports []bool
			s.SetCompactionRunningFunc(func(on bool) { mu.Lock(); reports = append(reports, on); mu.Unlock() })
			var warnings []events.WarningData
			drained := make(chan struct{})
			s.ConsumeEventsLossless(func(ev events.SessionEvent) {
				if warning, ok := ev.Data.(events.WarningData); ok {
					warnings = append(warnings, warning)
				}
			}, func() { close(drained) })

			if err := s.RequestCompaction(); err != nil {
				t.Fatal(err)
			}
			awaitValue(t, summarizer.entered, "the summarizer call")
			tc.end(t, s)

			mu.Lock()
			got := slices.Clone(reports)
			mu.Unlock()
			if !slices.Equal(got, []bool{true, false}) {
				t.Errorf("running reports when %s returned = %v, want start and end", tc.name, got)
			}
			if history := currentHistory(t, s); len(history) != before || holdsSummary(t, s) {
				t.Errorf("history holds %d turns after %s, want the %d it had", len(history), tc.name, before)
			}
			s.Close()
			awaitValue(t, drained, "the last event")
			if len(warnings) != 0 {
				t.Errorf("%s was reported as a failure: %+v", tc.name, warnings)
			}
		})
	}
}

// The process stays resident for a compaction nobody waits for, and only for it.
func TestRequestedCompactionHoldsRetirement(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	controller, err := NewRetirementController(time.Hour, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(s); err != nil {
		t.Fatal(err)
	}
	if err := s.RequestCompaction(); err != nil {
		t.Fatal(err)
	}
	awaitValue(t, summarizer.entered, "the summarizer call")

	held := func() bool {
		return slices.ContainsFunc(controller.Snapshot().Blockers, func(b RetirementBlocker) bool { return b.Category == "turn" })
	}
	if !held() {
		t.Error("the process may retire under a running compaction")
	}
	s.mu.Lock()
	running := s.requestedCompaction
	s.mu.Unlock()
	close(summarizer.release)
	awaitValue(t, running.done, "the end of the compaction")
	if held() {
		t.Error("a finished compaction still holds the process")
	}
}

type failAfterCreateFile struct {
	afero.File
	writes int
}

func (f *failAfterCreateFile) Write(data []byte) (int, error) {
	if f.writes > 0 {
		return 0, errors.New("fixture-compaction-append-failure")
	}
	f.writes++
	return f.File.Write(data)
}

type failAfterCreateFS struct{ afero.Fs }

func (fs failAfterCreateFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &failAfterCreateFile{File: f}, nil
}

func TestFallbackCompactionWriteFailureStillResetsEnvironmentTracker(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "env-compaction-write-error", func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("unused")} }, withDir(t.TempDir()))
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriterWithFS(failAfterCreateFS{Fs: afero.NewMemMapFs()}, "/session.jsonl", transcript.Header{SessionID: s.id})
	if err != nil {
		t.Fatal(err)
	}
	s.attentionMu.Lock()
	s.mu.Lock()
	old := s.transcript
	s.transcript = writer
	s.recorder.Attach()
	s.mu.Unlock()
	s.attentionMu.Unlock()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	warnings := newChanCollector()
	go warnings.drain(s)
	s.handleCompactionTurn(schema.NewTurn(schema.TurnSummary, llm.Assistant("summary")))
	if s.envTracker.State().HasSent {
		t.Fatal("environment tracker retained a snapshot after compaction replaced history")
	}
	s.Close()
	<-warnings.done
	if !warnings.contains("fixture-compaction-append-failure") {
		t.Fatalf("compaction transcript write failure was not reported: %v", warnings.messages())
	}
}

func TestForceCompact_EnqueuesSingleTaskListReminder(t *testing.T) {
	t.Parallel()
	sess, _ := newCompactableSession(t)
	muteNoteElicitation(sess)
	if _, err := sess.getOrCreateTaskStore().Append([]taskpkg.TaskInput{{
		Type:        taskpkg.TaskTypeImplement,
		Description: "Fix compaction dedupe",
		Prompt:      "Ensure single task reminder",
	}}); err != nil {
		t.Fatalf("seed taskStore: %v", err)
	}

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.requestForceCompact("summarize earlier rounds"); err != nil {
		t.Fatalf("requestForceCompact: %v", err)
	}
	sess.applyPendingForceCompact(context.Background())

	sess.mu.Lock()
	queued := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	var taskReminders int
	for _, msg := range queued {
		if msg.Kind == events.SteeringKindTaskList {
			taskReminders++
		}
	}
	if taskReminders != 1 {
		t.Fatalf("ForceCompact enqueued %d SteeringKindTaskList reminders across checkpoint+summary layers, want 1", taskReminders)
	}

	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()
	sess.handleCompactionTurn(schema.NewTurn(schema.TurnUserInput, llm.User("ordinary turn")))
	sess.mu.Lock()
	afterNonCompaction := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	for _, msg := range afterNonCompaction {
		if msg.Kind == events.SteeringKindTaskList {
			t.Fatalf("non-compaction turn passed to handleCompactionTurn enqueued SteeringKindTaskList: %+v", msg)
		}
	}
}

// The competing fold must be the only writer holding the transcript door.
// Suppress the request's own context-management fold before admitting inputs.
func seedFoldSnapshotInputs(t *testing.T, s *Session, prefix string) []string {
	t.Helper()
	s.mu.Lock()
	s.strategy = nil
	s.mu.Unlock()
	const rounds = 4
	final := func(llm.Request) llm.Response { return agenttest.FinalResponse(prefix + "-result") }
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(final, rounds)...))
	for i := range rounds {
		if _, err := s.ProcessInput(context.Background(), fmt.Sprintf("%s-input-%d", prefix, i), nil); err != nil {
			t.Fatal(err)
		}
	}
	original := s.ConversationProvenance().AdmittedInputs
	if len(original) != rounds {
		t.Fatalf("admitted inputs before the fold = %v, want %d", original, rounds)
	}
	return original
}

// TestRequestSnapshotDuringFoldCommitKeepsCoverageKnown pins the pairing of a
// request's history snapshot with the transcript door. A fold publishes the
// compacted history — whose marker references the frontier the fold minted —
// and records that frontier in the chain only when its transcript commit
// writes the marker, all inside one hold of the door. A request snapshotting
// inside that span would resolve the marker's frontier against a chain that
// does not hold it yet: coverage resolution marks the conversation unknown for
// good and caches empty coverage for the folded inputs, and a later successful
// commit cannot repair that request. Here a Compact parks between its
// publication and its transcript commit while a request builds; the request's
// coverage must stay known and complete.
func TestRequestSnapshotDuringFoldCommitKeepsCoverageKnown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "fold-commit-window-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-fold-commit-window-summary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	original := seedFoldSnapshotInputs(t, s, "opaque-fold-commit-window")

	// Park the fold between its publication and its transcript commit: the
	// live history already references the minted frontier, and the chain does
	// not hold it yet.
	inWindow := make(chan struct{})
	releaseFold := make(chan struct{})
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			close(inWindow)
			select {
			case <-releaseFold:
			// The park is released by the request goroutine, and a
			// snapshot that waits on the transcript door is exactly what this
			// bound exists to break: no completion signal can arrive while the
			// fold holds the door, so a hang here is the finding, not a slow
			// machine.
			case <-time.After(2 * time.Second):
				// A snapshot that holds the door cannot pass this park while
				// the fold holds it, so the timeout ends the park for both.
			}
		}
	})
	compactDone := make(chan error, 1)
	go func() { compactDone <- s.Compact(context.Background()) }()
	<-inWindow

	// The request builds against the parked fold. Its history snapshot runs
	// either mid-commit or behind the door, and either way must not adopt the
	// half-committed fold.
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() { close(releaseFold) }
	})
	requestDone := make(chan error, 1)
	go func() {
		var timings events.RoundTimings
		_, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
		requestDone <- err
	}()
	if err := <-compactDone; err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := <-requestDone; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	// The scenario really ran: the fold compacted the seeded prefix and left
	// its marker in the live history, so a frontier was published for the
	// snapshot to observe.
	live := currentHistory(t, s)
	if at := indexOfTurnText(live, "opaque-fold-commit-window-input-0"); at >= 0 {
		t.Fatalf("the parked fold did not compact the seeded prefix: the first input still stands at %d, so the window under test never opened", at)
	}
	foundMarker := false
	for _, turn := range live {
		foundMarker = foundMarker || turn.Kind == schema.TurnCheckpoint || turn.Kind == schema.TurnSummary
	}
	if !foundMarker {
		t.Fatal("the parked fold left no compaction marker in the live history, so no frontier was published for the snapshot to observe")
	}

	s.mu.Lock()
	prepared := slices.Clone(s.conversation.PreparedInputs)
	s.mu.Unlock()
	for _, id := range original {
		if !slices.Contains(prepared, id) {
			t.Fatalf("a request built while the fold committed lost the folded input %s: prepared=%v", id, prepared)
		}
	}
	if state := s.ConversationProvenance(); !state.Authoritative {
		t.Fatalf("a request built while the fold committed made the conversation unknown: state=%+v", state)
	}
}

// TestLeasedRequestSnapshotDuringFoldCommitKeepsCoverageKnown pins the same
// pairing on the leased-delegate path. A leased round presents the
// controller's own snapshot, taken after the round's first capture; a fold
// committing between the two reads leaves that snapshot holding the fold's
// marker while the staged coverage still describes the pre-fold chain, and
// resolving the marker's frontier against that map observes the fold
// half-committed. Here a Compact parks between its publication and its
// transcript commit while a leased request builds; the leased read must pair
// its history with the coverage of the same read, and the request's coverage
// must stay known and complete.
func TestLeasedRequestSnapshotDuringFoldCommitKeepsCoverageKnown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "leased-fold-commit-window-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-leased-fold-commit-window-summary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	s.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(s)
	c.mu.Unlock()

	original := seedFoldSnapshotInputs(t, s, "opaque-leased-fold-commit-window")

	// The boundary only decides anything when a turn sits at or after it, so
	// the round being built needs a turn in flight. This one carries thinking
	// from an instance the target does not speak for, which means the N4
	// provenance rule would strip it: only the in-flight exemption keeps it.
	// It is the newest turn, so the pre-fold boundary points at it and the
	// fold moves that boundary left with the turn.
	const leasedInFlightText = "opaque-leased-fold-commit-window-in-flight"
	s.mu.Lock()
	inFlight := assistantThinkingTurn("other-work", "gpt-5.2", "gpt-5.2")
	inFlight.Message.Content[1].Text = leasedInFlightText
	s.history = append(s.history, inFlight)
	s.turnBoundaries.InFlight = len(s.history) - 1
	s.mu.Unlock()

	// The snapshot hook spawns the fold only after the round's first capture,
	// then holds the request between its two history reads until the fold
	// parks: the leased read must land inside the park, never before the fold
	// publishes.
	inWindow := make(chan struct{})
	releaseFold := make(chan struct{})
	compactDone := make(chan error, 1)
	beforeFoldTurns := 0
	beforeFoldBaseline := 0
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			close(inWindow)
			select {
			case <-releaseFold:
			// The request's completion releases this park in milliseconds once
			// its leased read passes the window; when that read instead waits on
			// the door this park holds, a lock waiter exposes no signal to await,
			// so this far-above ceiling is what ends the park for it.
			case <-time.After(2 * time.Second):
			}
		}
		cfg.afterModelHistorySnapshot = func() {
			s.mu.Lock()
			beforeFoldTurns = len(s.history)
			beforeFoldBaseline = s.turnBoundaries.InFlight
			s.mu.Unlock()
			go func() { compactDone <- s.Compact(context.Background()) }()
			<-inWindow
		}
	})
	requestDone := make(chan error, 1)
	builtReq := make(chan llm.Request, 1)
	go func() {
		var timings events.RoundTimings
		ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
		// Round 1, not 0: round zero initializes the boundary to the current
		// history length, which would erase the in-flight boundary seeded above
		// and make the exemption vacuous.
		prepared, err := s.prepareModelRequestWithError(ctx, 1, &timings)
		req := prepared.request
		builtReq <- req
		requestDone <- err
	}()
	if err := <-requestDone; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	req := <-builtReq
	close(releaseFold)
	if err := <-compactDone; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The scenario really ran: the fold compacted the seeded prefix and left
	// its marker in the live history, so a frontier was published for the
	// leased read to observe.
	live := currentHistory(t, s)
	if at := indexOfTurnText(live, "opaque-leased-fold-commit-window-input-0"); at >= 0 {
		t.Fatalf("the parked fold did not compact the seeded prefix: the first input still stands at %d, so the window under test never opened", at)
	}
	foundMarker := false
	for _, turn := range live {
		foundMarker = foundMarker || turn.Kind == schema.TurnCheckpoint || turn.Kind == schema.TurnSummary
	}
	if !foundMarker {
		t.Fatal("the parked fold left no compaction marker in the live history, so no frontier was published for the leased read to observe")
	}
	// The fold and the leased read are serialized by the transcript door, so
	// exactly one of them goes first. Whichever wins, the request must be
	// self-consistent: it either presents the pre-fold history (the fold had
	// not published when it read) or the compacted one (the fold went first).
	// A request built from a half-committed fold — the marker present with the
	// folded-away input still standing — is the failure this pins.
	presentedInput := false
	presentedSummary := false
	for _, m := range req.Messages {
		presentedInput = presentedInput || strings.Contains(m.Text(), "opaque-leased-fold-commit-window-input-0")
		presentedSummary = presentedSummary || strings.Contains(m.Text(), "[CONTEXT SUMMARY]")
	}
	if !presentedInput && !presentedSummary {
		t.Fatal("the leased request dropped the folded-away input but presented no summary: it read a fold mid-commit")
	}

	s.mu.Lock()
	prepared := slices.Clone(s.conversation.PreparedInputs)
	s.mu.Unlock()
	for _, id := range original {
		if !slices.Contains(prepared, id) {
			t.Fatalf("a leased request built while the fold committed lost the folded input %s: prepared=%v", id, prepared)
		}
	}
	if state := s.ConversationProvenance(); !state.Authoritative {
		t.Fatalf("a leased request built while the fold committed made the conversation unknown: state=%+v", state)
	}

	// The boundary indexes the projection it ships with. A fold landing between
	// the round's first capture and the leased read shrinks the history, so the
	// earlier boundary can point past what the leased snapshot holds — or at a
	// turn that is not the first of the in-flight round. Either way an in-flight
	// round loses the replay exemption that keeps its thinking on a
	// same-protocol fallback. Assert on the request this path actually built,
	// not on a later re-projection: only the built request shows which boundary
	// the round used.
	if beforeFoldBaseline >= beforeFoldTurns {
		t.Fatalf("the round's pre-fold capture held %d turns and a boundary at %d: no turn was in flight, so this window proves nothing about re-pairing the boundary", beforeFoldTurns, beforeFoldBaseline)
	}
	// The in-flight turn is the only history turn carrying thinking, so the
	// presence check below speaks for that turn alone.
	if !hasContentKind(req.Messages, llm.ContentThinking) {
		t.Fatalf("the leased request stripped the in-flight turn's thinking: its boundary did not exempt a turn the fold had moved below the pre-fold index (pre-fold boundary %d, request built from %d turns)", beforeFoldBaseline, len(req.Messages))
	}
	carriedInFlight := false
	for _, m := range req.Messages {
		carriedInFlight = carriedInFlight || strings.Contains(m.Text(), leasedInFlightText)
	}
	if !carriedInFlight {
		t.Fatalf("the leased request dropped the in-flight turn's answer text, so the thinking above came from somewhere else: %d turns", len(req.Messages))
	}
	// The divergence the exemption rests on: the fold moved the in-flight turn
	// left, so the pre-fold boundary no longer indexes it. Reading a fresh
	// projection here would confirm the session's own bookkeeping, which the
	// fold corrects either way; this check proves the two captures disagree.
	projection := s.delegateModelHistorySnapshotWithCoverage()
	if projection.boundaries.InFlight < 0 || projection.boundaries.InFlight > len(projection.turns) {
		t.Fatalf("leased projection boundary %d does not index its own snapshot of %d turns", projection.boundaries.InFlight, len(projection.turns))
	}
	if len(projection.turns) >= beforeFoldTurns {
		t.Fatalf("the fold did not shrink the snapshot (%d turns, before %d): the two captures agree, so this window proves nothing about re-pairing the boundary", len(projection.turns), beforeFoldTurns)
	}
	if projection.boundaries.InFlight >= beforeFoldBaseline {
		t.Fatalf("the fold left the boundary where the round's first capture put it (%d, was %d) while shrinking the snapshot to %d turns: a boundary borrowed from the earlier capture indexes a turn this snapshot no longer holds, so the window never opens", projection.boundaries.InFlight, beforeFoldBaseline, len(projection.turns))
	}
	if at := indexOfTurnText(projection.turns, leasedInFlightText); at != projection.boundaries.InFlight {
		t.Fatalf("projection boundary %d does not open at the in-flight turn's position %d", projection.boundaries.InFlight, at)
	}
}

// TestLeasedRequestKeepsASteerAcceptedAfterTheFirstCapture pins the leased
// snapshot's reach past history expansion. A leased round expands its request
// from the controller's own later snapshot, but continuation planning used to
// be handed the round's FIRST capture. Planning may rebuild the messages from
// the turns it is given — a delta is expressed relative to an anchor — so a
// turn present in the expanded request but absent from that earlier capture was
// dropped from the request the provider received, and the session then marked
// it consumed.
//
// The turn planted here is a message accepted while the round runs, so it can
// only reach the request through the later snapshot. It is user input rather
// than a steering turn because a continuation delta is only expressible over
// the kinds planning accepts, and a steering turn would force full history and
// leave this window unexercised.
func TestLeasedRequestKeepsASteerAcceptedAfterTheFirstCapture(t *testing.T) {
	t.Parallel()
	const steerText = "opaque-leased-continuation-steer"
	root, dir := t.TempDir(), t.TempDir()
	adapter := &agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	}
	adapter.SetSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("opaque-leased-continuation-result") },
	})
	client := llm.NewClient()
	client.Register(adapter)
	s := newScriptedSummaryCompactSession(t, "leased-continuation-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque\n[END SUMMARY]")}
	}, withClient(client), withConfig(SessionConfig{
		StateDir:        dir,
		MemoryStateRoot: root,
		// Continuation must be live, or planning returns before it can rebuild
		// anything and the window this test opens goes unexercised.
		OpenAIResponsesContinuation: "auto",
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(t.TempDir()),
			responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
				llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
			},
		},
	}), withStateDir(dir))
	defer s.Close()
	drainSessionEvents(s)

	// An eligible anchor, so planning takes the delta path rather than falling
	// back to full history.
	anchor := phase9MatchingAnchor("resp_leased_continuation")
	anchor.Timestamp = time.Now()
	s.mu.Lock()
	s.history = append(s.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("opaque-leased-continuation-pre-anchor")),
		anchor,
		// A turn already after the anchor: without it the delta over the
		// round's first capture is empty and planning falls back to full
		// history, which carries every message and would hide the defect this
		// test exists to catch.
		schema.NewTurn(schema.TurnUserInput, llm.User("opaque-leased-continuation-first-delta-turn")),
	)
	s.strategy = nil
	s.mu.Unlock()

	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	// Its own controller goes back before the session closes. Nothing finishes
	// the harness's run, so closing on the harness would wait for it until the
	// stop's whole share of the close budget is spent.
	own := s.delegateController
	s.delegateController = c
	defer func() { s.delegateController = own }()
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(s)
	c.mu.Unlock()

	// The steer lands after the round's first capture and before its leased
	// read: exactly the window a stale continuation slice cannot see.
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			s.mu.Lock()
			s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(steerText)))
			s.mu.Unlock()
		}
	})

	var timings events.RoundTimings
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	prepared, err := s.prepareModelRequestWithError(ctx, 0, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	// The scenario ran only if planning really chose the delta path: on full
	// history the whole request is present and a dropped steer is impossible.
	if req.HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("history mode = %q, want %q: the request did not take the continuation path this window is about", req.HistoryMode, llm.HistoryModeResponsesDelta)
	}
	if !requestMessagesContainText(req.Messages, steerText) {
		t.Fatal("the leased request dropped a message accepted after the round's first capture: continuation planning rebuilt the messages from the earlier snapshot")
	}
}

// newRedisclosureSession builds the standard deferred-tools harness session: a
// stepped cheap-model responder, real registry, temp state. The adapter is
// returned so a test can inspect the requests its steps served.
func newRedisclosureSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", steps...)
	c.Register(adapter)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess, adapter
}

// redisclosureTurns returns the session's resident history turns carrying a
// schema-disclosure notification naming the given tool.
func redisclosureTurns(sess *Session, name string) []schema.Turn {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var out []schema.Turn
	for _, t := range sess.history {
		if t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindNotification && strings.Contains(t.Message.Text(), `"name":"`+name+`"`) {
			out = append(out, t)
		}
	}
	return out
}

// summarizeStep is the standard cheap-model fold responder.
func summarizeStep() func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response {
		return agenttest.FinalResponse("summary of earlier turns")
	}
}

// runToolRecorded drives one call through result assembly so complete schema
// items are recorded on its tool-result turn exactly as in a live round: the
// assistant's call turn is recorded before dispatch, the way the lifecycle
// emits it, so the history a fold sees is shaped like production's.
func runToolRecorded(t *testing.T, sess *Session, call llm.ToolCallData) tool.ExecResult {
	t.Helper()
	ctx := tripwireCtx(t)
	assistant := schema.NewTurn(schema.TurnAssistant, agenttest.ToolCallResponse(call).Message)
	sess.recordTurn(assistant, assistant)
	sess.beginToolRound()
	results := []tool.ExecResult{sess.execTool(ctx, call, "")}
	if err := sess.persistToolResults(ctx, []llm.ToolCallData{call}, results); err != nil {
		t.Fatalf("persistToolResults(%s): %v", call.Name, err)
	}
	return results[0]
}

// TestCompactionProactivelyRedisclosesFoldedToolSchemas pins the proactive
// repair: after a fold removes the turns that carried a deferred tool's
// schema disclosure, the fold's own steering must re-queue that tool's full
// schema (with disclosure keys, so prevalidation sees it as disclosed) — the
// next call should not have to fail first.
func TestCompactionProactivelyRedisclosesFoldedToolSchemas(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep())
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)

	// The model has used manage_worktree; its schema disclosure is recorded
	// on the tool-result turn, exactly as in a live round.
	used := llm.ToolCallData{ID: "mw-used-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	first := runToolRecorded(t, sess, used)
	if !first.IsError || !strings.Contains(first.Output, `"name":"manage_worktree"`) {
		t.Fatalf("test setup: first invalid manage_worktree missing schema disclosure: isErr=%v out=%q", first.IsError, first.Output)
	}

	// Push the disclosure-bearing turns out of the retained tail so the fold
	// drops them, then fold.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The fold must have appended the tool's full schema as a retained
	// machinery turn, with disclosure keys so prevalidation sees it as
	// disclosed.
	notices := redisclosureTurns(sess, "manage_worktree")
	if len(notices) == 0 {
		t.Fatalf("compaction folded away manage_worktree's recorded schema disclosure, so the next call would fail prevalidation; the fold must proactively re-append the full schema. History: %+v", sess.history)
	}
	if keys := notices[0].Message.Content[0].SchemaDisclosureKeys; keys == nil || len(*keys) == 0 {
		t.Fatalf("re-disclosure turn carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", notices[0])
	}
}

// TestCompactionRedisclosesDeferredToolDisclosedButNeverCalled pins the
// never-called case: a fold that removes the turn carrying a keyed schema
// disclosure must re-disclose that tool even though no call was recorded.
func TestCompactionRedisclosesDeferredToolDisclosedButNeverCalled(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep())
	defer sess.Close()

	sess.appendDelegateStarterKitDisclosure("Inspect the worktree with manage_worktree.")
	if before := redisclosureTurns(sess, "manage_worktree"); len(before) == 0 {
		t.Fatalf("test setup: starter-kit disclosure omitted manage_worktree")
	}

	// Push the disclosure-bearing turn out of the retained tail so the fold
	// drops it.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	notices := redisclosureTurns(sess, "manage_worktree")
	if len(notices) == 0 {
		t.Fatalf("compaction folded away manage_worktree's keyed schema disclosure with no recorded call, so the next call would fail prevalidation")
	}
	if keys := notices[0].Message.Content[0].SchemaDisclosureKeys; keys == nil || len(*keys) == 0 {
		t.Fatalf("re-disclosure turn carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", notices[0])
	}
}

// TestCompactionRedisclosesDeferredToolSchemaAcrossSecondFold pins the
// second-fold case: the first re-disclosure is itself a keyed disclosure, so
// a later fold must renew it from that record rather than from the original
// call the first fold already removed.
func TestCompactionRedisclosesDeferredToolSchemaAcrossSecondFold(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep(), func(llm.Request) llm.Response {
		return agenttest.FinalResponse("second summary of earlier turns")
	})
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	used := llm.ToolCallData{ID: "mw-second-fold", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	runToolRecorded(t, sess, used)
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	if notices := redisclosureTurns(sess, "manage_worktree"); len(notices) == 0 {
		t.Fatalf("first fold did not re-disclose manage_worktree")
	}

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	notices := redisclosureTurns(sess, "manage_worktree")
	if len(notices) == 0 {
		t.Fatalf("second fold folded away the keyed re-disclosure for manage_worktree, so the next call would fail prevalidation")
	}
	if keys := notices[0].Message.Content[0].SchemaDisclosureKeys; keys == nil || len(*keys) == 0 {
		t.Fatalf("re-disclosure turn carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", notices[0])
	}
}

// TestCompactionWithoutDeferredToolUseSteersNoSchemaNotices is the spam guard:
// a fold of a span with no deferred tool calls must not queue any schema
// disclosure.
func TestCompactionWithoutDeferredToolUseSteersNoSchemaNotices(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep())
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	sess.mu.Lock()
	var disclosureTurns []schema.Turn
	for _, t := range sess.history {
		if t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindNotification && strings.Contains(t.Message.Text(), deferredSchemaNoticeHeading) {
			disclosureTurns = append(disclosureTurns, t)
		}
	}
	sess.mu.Unlock()
	if len(disclosureTurns) > 0 {
		t.Fatalf("fold of a span with no deferred tool use still appended a schema disclosure: %+v", disclosureTurns)
	}
}

// TestFoldedSchemaRedisclosureRidesTheFirstPostFoldRequest pins the
// automatic-compaction window: a fold that runs inside request preparation
// must land the re-disclosure in the very request being prepared — the
// model's next call in this round is the one the schema must save. A queued
// notice would arrive one round late, after the failed call it exists to
// prevent.
func TestFoldedSchemaRedisclosureRidesTheFirstPostFoldRequest(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "real-round-redisclosure-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))

	used := llm.ToolCallData{ID: "mw-auto-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	runToolRecorded(t, s, used)
	forceRealRoundSummaryFold(t, s, 0.5, 0.85)

	var rt events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(tripwireCtx(t), 1, &rt)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError (fold round): %v", err)
	}
	text := requestText(req)
	if !strings.Contains(text, "Compaction folded away") || !strings.Contains(text, `"name":"manage_worktree"`) {
		t.Fatalf("the first post-fold request omits the re-disclosed manage_worktree schema:\n%s", text)
	}
}

// TestFoldedSchemaRedisclosureDeliversInTheNextRequest pins the tail the
// history-level assertions trust: the fold's appended schema must actually
// reach the next model request, so the model sees the schema before its
// next call instead of re-learning it from a failed round trip.
func TestFoldedSchemaRedisclosureDeliversInTheNextRequest(t *testing.T) {
	t.Parallel()
	sess, adapter := newRedisclosureSession(t, summarizeStep(),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	used := llm.ToolCallData{ID: "mw-used-2", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	runToolRecorded(t, sess, used)
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	before := len(adapter.Requests())
	if _, err := sess.ProcessInput(tripwireCtx(t), "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) <= before {
		t.Fatalf("the post-fold input drove %d new requests, want at least one", len(reqs)-before)
	}
	last := requestText(reqs[len(reqs)-1])
	if !strings.Contains(last, "Compaction folded away") || !strings.Contains(last, `"name":"manage_worktree"`) {
		t.Fatalf("post-fold request omits the re-disclosed manage_worktree schema:\n%s", last)
	}
}

// makeSteeringSeed builds ordinary user turns with no steering metadata.
func makeSteeringSeed(n int) []schema.Turn {
	turns := make([]schema.Turn, n)
	for i := range turns {
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.User("turn"))
	}
	return turns
}

// countSteering counts TurnSteering turns whose text contains substr.
func countSteering(history []schema.Turn, substr string) int {
	n := 0
	for _, t := range history {
		if t.Kind == schema.TurnSteering && strings.Contains(t.Message.Text(), substr) {
			n++
		}
	}
	return n
}

// These fixtures have no other source of steering. An extra untagged turn
// would deliver a second message even if the typed handoff count were right.
func requireNoteHandoffs(t *testing.T, turns []schema.Turn, note string, want int) {
	t.Helper()
	count := 0
	for _, turn := range turns {
		text := turn.Message.Text()
		if turn.Kind != schema.TurnSteering && turn.SteeringKind != events.SteeringKindNoteHandoff && !strings.Contains(text, note) {
			continue
		}
		if turn.Kind != schema.TurnSteering || turn.SteeringKind != events.SteeringKindNoteHandoff {
			t.Fatalf("unexpected handoff: turn=%q steering=%q text=%q", turn.Kind, turn.SteeringKind, text)
		}
		frame, payload, ok := strings.Cut(text, "\n")
		if !ok || strings.TrimSpace(frame) == "" || strings.Contains(frame, note) || payload != note {
			t.Fatalf("want a frame followed by the exact note %q, got %q", note, text)
		}
		count++
	}
	if count != want {
		t.Fatalf("note handoffs = %d, want %d", count, want)
	}
}

// seedSessionHistory appends n ordinary TurnUserInput turns to s.history under
// s.mu. This gives the compaction layers enough history to exercise the
// checkpoint path (checkpoint preserves only the recent PreserveRecentTurns).
func seedSessionHistory(t *testing.T, s *Session, n int) {
	t.Helper()
	s.mu.Lock()
	s.history = append(s.history, makeSteeringSeed(n)...)
	s.mu.Unlock()
}

// seedNumberedSessionHistory appends n distinctly-numbered TurnUserInput turns
// (text "turn 0".."turn N-1") to s.history under s.mu. Unlike
// seedSessionHistory's identical placeholder turns, the unique text lets a
// test locate one specific pre-fold turn's actual post-fold position by
// content — ground truth — instead of trusting a hand-derived index formula
// for it (issue #634's baseline math has a checkpoint/summarize interaction
// subtle enough that a formula is easy to get wrong).
func seedNumberedSessionHistory(t *testing.T, s *Session, n int) {
	t.Helper()
	s.mu.Lock()
	for i := range n {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d", i))))
	}
	s.mu.Unlock()
}

// indexOfTurnText returns the index of the first turn whose message text
// equals want, or -1 if none matches.
func indexOfTurnText(history []schema.Turn, want string) int {
	for i, t := range history {
		if t.Message.Text() == want {
			return i
		}
	}
	return -1
}

// currentHistory returns a snapshot of s.history under s.mu.
func currentHistory(t *testing.T, s *Session) []schema.Turn {
	t.Helper()
	s.mu.Lock()
	turns := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	// A turn past the preserve tail carries a stub between turns, so a fold's
	// assertions read the history hydrated.
	return s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, turns)
}

// forcePressureAbove drives the context manager's reported pressure to at least
// frac by recording a large exact input-token count for the current history
// length. The compaction layers reset lastInputTokens to 0, so this must be
// re-applied after each compaction to re-arm pressure.
func forcePressureAbove(t *testing.T, s *Session, frac float64) {
	t.Helper()
	cw := s.contextMgr.EstimateUsage(nil, 0).Window
	if cw <= 0 {
		t.Fatalf("context window size is %d; cannot force pressure", cw)
	}
	s.mu.Lock()
	histLen := len(s.history)
	s.mu.Unlock()
	tokens := int(frac*float64(cw)) + 1
	s.contextMgr.RecordInputTokens(tokens, histLen, "")
	if got := s.contextMgr.Pressure(currentHistory(t, s), 0); got < frac {
		t.Fatalf("forcePressureAbove: pressure %.3f < target %.3f", got, frac)
	}
}

// muteNoteElicitation replaces the note elicitor with a no-op so tests that script
// exact model steps are not perturbed by the default-on elicitation call.
func muteNoteElicitation(s *Session) {
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
}

// turnTexts returns each turn's message text, in order, for an equality check
// between a resumed history and the live session's history.
func turnTexts(turns []schema.Turn) []string {
	out := make([]string, 0, len(turns))
	for _, t := range turns {
		out = append(out, t.Message.Text())
	}
	return out
}

// forceRealRoundSummaryFold arms a real model request to run its ManageContext
// summarize layer and park on the cheap-model call, so a test can record a
// turn while the fold is in flight. The deterministic checkpoint layer is
// disabled, and no pre-fold turns are kept, so the fold's own marker + replay
// copies are the whole shape the transcript is expected to have. pressureAt
// must clear summarizeThreshold but stay under the model's max_input budget:
// a fold that fails to compact leaves the history (and its token estimate) at
// the forced pressure, and the request must still dispatch.
func forceRealRoundSummaryFold(t *testing.T, s *Session, summarizeThreshold, pressureAt float64) {
	t.Helper()
	muteNoteElicitation(s)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold
	s.contextMgr.CheckpointThreshold = 2.0
	s.contextMgr.SummarizeThreshold = summarizeThreshold
	forcePressureAbove(t, s, pressureAt)
	s.contextMgr.PreserveRecentTurns = 0
}

// chanCollector accumulates warning messages from a session's event stream.
// done closes when drain has consumed every event (after the session's Events
// channel closes on Close), so a test can wait for all warnings to be recorded
// before asserting rather than racing the drain goroutine.
type chanCollector struct {
	mu       sync.Mutex
	msgs     []string
	warnData []events.WarningData
	done     chan struct{}
}

// newChanCollector returns a collector whose done channel is ready, so a test
// can Close the session and then wait on done for drain to finish before it
// asserts on the accumulated warnings.
func newChanCollector() *chanCollector {
	return &chanCollector{done: make(chan struct{})}
}

func (c *chanCollector) drain(sess *Session) {
	for ev := range sess.Events() {
		if ev.Kind == events.EventWarning {
			if w, ok := ev.Data.(events.WarningData); ok {
				c.mu.Lock()
				c.msgs = append(c.msgs, w.Message)
				c.warnData = append(c.warnData, w)
				c.mu.Unlock()
			}
		}
	}
	close(c.done)
}

func (c *chanCollector) contains(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

func (c *chanCollector) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.msgs...)
}

// warnings returns the full WarningData payloads seen so far, for assertions
// that need a warning's title or hint rather than its message text.
func (c *chanCollector) warnings() []events.WarningData {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]events.WarningData(nil), c.warnData...)
}

func retainedNoteCount(turns []schema.Turn) int {
	n := 0
	for _, turn := range turns {
		if turn.SteeringKind == events.SteeringKindNoteHandoff {
			n++
		}
	}
	return n
}

// compactionHookSession is a session whose plugin declares a PreCompact and a
// PostCompact command hook. Each hook appends its stdin (the hook input JSON) to
// its capture file, so a test can decode exactly what each event delivered and
// count how often it fired.
type compactionHookSession struct {
	sess *Session
	pre  string
	post string
}

// doneResponder is the one text reply this fixture's scripted model gives every
// round, named once so the fixture's repeated steps read as deliberate.
func doneResponder(llm.Request) llm.Response { return agenttest.FinalResponse("done") }

// newCompactionHookSession builds the fixture around strategy, which decides
// whether a request-time fold reports a real compaction. A capture file that the
// hook never ran leaves no file, which readCompactionHookInputs reports as no
// runs.
func newCompactionHookSession(t *testing.T, strategy contextmgr.Strategy) compactionHookSession {
	t.Helper()
	control := t.TempDir()
	prePath := filepath.Join(control, "pre-compact-input.jsonl")
	postPath := filepath.Join(control, "post-compact-input.jsonl")
	appendStdin := func(path string) string {
		return "cat >> " + shellquote.Literal(path) + "; echo >> " + shellquote.Literal(path)
	}
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreCompact": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": appendStdin(prePath)},
				}},
			},
			"PostCompact": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": appendStdin(postPath)},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "compaction-hook-plugin", string(hooksJSON))

	// Three identical rounds: the fold's request, then the summary request, then
	// whichever the strategy lets through. Same reply every time, so the steps
	// are built rather than written out.
	steps := make([]func(llm.Request) llm.Response, 3)
	for i := range steps {
		steps[i] = doneResponder
	}
	sess := newSession(t,
		withDir(t.TempDir()),
		withSteps(steps...),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			PluginDirs:       []string{pluginDir},
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly: testConfig{
				skipGitSnapshot:         true,
				contextStrategyOverride: strategy,
			},
		}),
	)
	return compactionHookSession{sess: sess, pre: prePath, post: postPath}
}

// readCompactionHookInputs decodes every hook input a capture file holds, in
// run order. A missing file means the hook never ran.
func readCompactionHookInputs(t *testing.T, path string) []hooks.Input {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read hook capture %s: %v", path, err)
	}
	var inputs []hooks.Input
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var input hooks.Input
		if err := json.Unmarshal([]byte(line), &input); err != nil {
			t.Fatalf("decode hook input %q: %v", line, err)
		}
		inputs = append(inputs, input)
	}
	return inputs
}

// TestPostCompact_FiresOncePerRealCompaction proves a request-time fold that
// compacted nothing fires no PostCompact, while /compact fires manual and a
// pressure fold fires auto.
func TestPostCompact_FiresOncePerRealCompaction(t *testing.T) {
	noop := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: false})
	if _, err := noop.sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := readCompactionHookInputs(t, noop.pre); len(got) != 0 {
		t.Fatalf("a fold that emitted no compaction ran PreCompact %d time(s): %+v", len(got), got)
	}
	if got := readCompactionHookInputs(t, noop.post); len(got) != 0 {
		t.Fatalf("a fold that compacted nothing fired PostCompact %d time(s): %+v", len(got), got)
	}

	pressure := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: true})
	if _, err := pressure.sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	post := readCompactionHookInputs(t, pressure.post)
	if len(post) != 1 {
		t.Fatalf("a pressure fold fired PostCompact %d time(s), want 1: %+v", len(post), post)
	}
	if post[0].Trigger != "auto" {
		t.Fatalf("a pressure fold's PostCompact trigger = %q, want auto", post[0].Trigger)
	}

	manual := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: true})
	if err := manual.sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	post = readCompactionHookInputs(t, manual.post)
	if len(post) != 1 {
		t.Fatalf("/compact fired PostCompact %d time(s), want 1: %+v", len(post), post)
	}
	if post[0].Trigger != "manual" {
		t.Fatalf("/compact's PostCompact trigger = %q, want manual", post[0].Trigger)
	}
}

// TestPreCompact_CarriesTriggerAndInstructions proves the input's trigger and
// custom_instructions match the fold: manual and absent custom_instructions for
// /compact (evener's Compact carries none), and auto with the fold's
// instructions for a fold given them (compact_context), auto and absent for a
// pressure fold.
func TestPreCompact_CarriesTriggerAndInstructions(t *testing.T) {
	pressure := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: true})
	if _, err := pressure.sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	pre := readCompactionHookInputs(t, pressure.pre)
	if len(pre) != 1 {
		t.Fatalf("a pressure fold ran PreCompact %d time(s), want 1: %+v", len(pre), pre)
	}
	if pre[0].Trigger != "auto" {
		t.Fatalf("a pressure fold's PreCompact trigger = %q, want auto", pre[0].Trigger)
	}
	if pre[0].CustomInstructions != nil {
		t.Fatalf("a pressure fold's custom_instructions = %q, want absent", *pre[0].CustomInstructions)
	}

	const instructions = "condense the API notes"
	steered := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: true})
	if ok, refusal := steered.sess.foldWithForceCompact(context.Background(), instructions, nil, triggerAuto, false); !ok {
		t.Fatalf("fold with instructions lost publication: %v", refusal)
	}
	pre = readCompactionHookInputs(t, steered.pre)
	if len(pre) != 1 {
		t.Fatalf("a fold with instructions ran PreCompact %d time(s), want 1: %+v", len(pre), pre)
	}
	if pre[0].Trigger != "auto" {
		t.Fatalf("compact_context's PreCompact trigger = %q, want auto", pre[0].Trigger)
	}
	if pre[0].CustomInstructions == nil || *pre[0].CustomInstructions != instructions {
		t.Fatalf("custom_instructions = %v, want %q", pre[0].CustomInstructions, instructions)
	}

	// Whitespace alone is absence, not an instruction: Claude's null means the
	// user passed nothing.
	blank := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: true})
	if ok, refusal := blank.sess.foldWithForceCompact(context.Background(), "   ", nil, triggerAuto, false); !ok {
		t.Fatalf("fold with whitespace instructions lost publication: %v", refusal)
	}
	pre = readCompactionHookInputs(t, blank.pre)
	if len(pre) != 1 {
		t.Fatalf("a fold with whitespace instructions ran PreCompact %d time(s), want 1: %+v", len(pre), pre)
	}
	if pre[0].CustomInstructions != nil {
		t.Fatalf("whitespace-only custom_instructions = %q, want absent", *pre[0].CustomInstructions)
	}

	manual := newCompactionHookSession(t, compactionEventStrategy{emitCompaction: true})
	if err := manual.sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	pre = readCompactionHookInputs(t, manual.pre)
	if len(pre) != 1 {
		t.Fatalf("/compact ran PreCompact %d time(s), want 1: %+v", len(pre), pre)
	}
	if pre[0].Trigger != "manual" {
		t.Fatalf("/compact's PreCompact trigger = %q, want manual", pre[0].Trigger)
	}
	if pre[0].CustomInstructions != nil {
		t.Fatalf("/compact's custom_instructions = %q, want absent", *pre[0].CustomInstructions)
	}
}

// TestPostCompact_CarriesCompactSummary proves compact_summary is the fold's
// summary text: a real /compact over the production context manager writes a
// checkpoint and then a summary, and the summary — not the checkpoint — is what
// PostCompact reports.
func TestPostCompact_CarriesCompactSummary(t *testing.T) {
	const summaryMarker = "SUMMARY-SENTINEL"
	const summary = "[CONTEXT SUMMARY]\n## Progress\n" + summaryMarker + "\n[END SUMMARY]"
	s, postPath := newSummaryCompactionHookSession(t, "compact-summary-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(summary)}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): a real fold

	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	post := readCompactionHookInputs(t, postPath)
	if len(post) != 1 {
		t.Fatalf("/compact fired PostCompact %d time(s), want 1: %+v", len(post), post)
	}
	if !strings.Contains(post[0].CompactSummary, summaryMarker) {
		t.Fatalf("compact_summary = %q, want the fold's summary text", post[0].CompactSummary)
	}
	if strings.Contains(post[0].CompactSummary, "[CONTEXT CHECKPOINT]") {
		t.Fatalf("compact_summary = %q, want the summary, not the checkpoint", post[0].CompactSummary)
	}
}

// newSummaryCompactionHookSession builds a session whose folds run the real
// context manager (the cheap-model route answers the summarizer through
// responder) and whose plugin captures every PostCompact hook input.
func newSummaryCompactionHookSession(t *testing.T, provider string, responder func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	postPath := filepath.Join(t.TempDir(), "post-compact-input.jsonl")
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PostCompact": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{
						"type":    "command",
						"timeout": 10,
						"command": "cat >> " + shellquote.Literal(postPath) + "; echo >> " + shellquote.Literal(postPath),
					},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "compact-summary-hook-plugin", string(hooksJSON))

	s := newScriptedSummaryCompactSession(t, provider, responder,
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			PluginDirs:       []string{pluginDir},
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{skipGitSnapshot: true},
		}))
	return s, postPath
}

// TestPostCompact_SupersededFoldStaysSilent proves the second half of the gate:
// an older fold whose flush runs after a newer fold published fires no
// PostCompact, like every other last-write-wins effect. Only the newest
// publication's PostCompact fires, and it carries the newest summary.
func TestPostCompact_SupersededFoldStaysSilent(t *testing.T) {
	var summaries atomic.Int32
	s, postPath := newSummaryCompactionHookSession(t, "post-compact-order-cheap", func(llm.Request) llm.Response {
		n := summaries.Add(1)
		text := "[CONTEXT SUMMARY]\n## Progress\nfold-" + strconv.Itoa(int(n)) + "\n[END SUMMARY]"
		return llm.Response{Message: llm.Assistant(text)}
	})
	seedNumberedSessionHistory(t, s, 12)

	parked := make(chan struct{})
	release := make(chan struct{})
	var flushes atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		// Fold A parks BEFORE its flush, so its own supersession check runs
		// after fold B has published — the older-flush-runs-late ordering the
		// last-write-wins gate exists for.
		cfg.beforeFoldSideEffectsFlush = func() {
			if flushes.Add(1) == 1 {
				close(parked)
				<-release
			}
		}
	})

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: publishes, then parks before its flush
	}()
	<-parked

	if err := s.Compact(context.Background()); err != nil { // fold B: full fold in that window
		t.Fatalf("Compact (B): %v", err)
	}
	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	post := readCompactionHookInputs(t, postPath)
	if len(post) != 1 {
		t.Fatalf("PostCompact fired %d time(s), want 1: a superseded fold must stay silent: %+v", len(post), post)
	}
	if !strings.Contains(post[0].CompactSummary, "fold-2") {
		t.Fatalf("compact_summary = %q, want the newest fold's summary", post[0].CompactSummary)
	}
}

// TestPostCompact_HonorsTheFoldsCancellation proves PostCompact runs on the
// fold's context, like its PreCompact sibling: a request interrupted while the
// hook runs must not wait the hook's full timeout. The hook sleeps far longer
// than the test's bound; only a cancellation from the fold's ctx can end it in
// time. Falling back to the session lifetime fails this test after 10s (the
// hook's timeout).
func TestPostCompact_HonorsTheFoldsCancellation(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "post-compact-started")
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PostCompact": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{
						"type":    "command",
						"timeout": 10,
						"command": "touch " + shellquote.Literal(started) + "; sleep 30",
					},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "post-compact-cancel-plugin", string(hooksJSON))
	// Three identical scripted rounds: the fold's request, the summary request,
	// then whichever the strategy lets through. Built rather than written out, as
	// the sibling fixture does, so the repetition is deliberate.
	steps := make([]func(llm.Request) llm.Response, 3)
	for i := range steps {
		steps[i] = doneResponder
	}
	sess := newSession(t,
		withDir(t.TempDir()),
		withSteps(steps...),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			PluginDirs:       []string{pluginDir},
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly: testConfig{
				skipGitSnapshot:         true,
				contextStrategyOverride: compactionEventStrategy{emitCompaction: true},
			},
		}),
	)
	drainSessionEvents(sess)
	seedNumberedSessionHistory(t, sess, 12)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel once the hook is actually running, which is the interruption the
	// test is about: the fold's own work is done and only the hook is left.
	go func() {
		testwait.Until(t, "the PostCompact hook to start", func() bool {
			_, statErr := os.Stat(started)
			return statErr == nil
		})
		cancel()
	}()

	begin := time.Now()
	_ = sess.Compact(ctx)
	elapsed := time.Since(begin)
	sess.Close()

	// The hook must have run: a fold that never fired PostCompact would make the
	// timing below meaningless.
	if _, statErr := os.Stat(started); statErr != nil {
		t.Fatalf("PostCompact never started: %v", statErr)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("Compact took %s with a cancelled ctx, want well under the hook's 10s timeout: "+
			"PostCompact did not see the fold's cancellation", elapsed)
	}
}

// TestPostCompact_SupersessionReadAtTheHookNotFlushStart is the stale-flag
// case. Fold A's flush samples "am I newest?" at its start, then runs every
// deferred effect; a newer fold B publishing DURING that stretch means A's
// answer is stale by the time the hook would fire, and A would announce a
// summary that is no longer the newest compaction.
//
// The seam used here is afterFoldSideEffectsFlush, which sits at the end of
// fold A's flush, so fold B publishes after A's flush-start check passed. Only
// fold B's PostCompact may run.
func TestPostCompact_SupersessionReadAtTheHookNotFlushStart(t *testing.T) {
	var summaries atomic.Int32
	var bPublished atomic.Bool
	s, postPath := newSummaryCompactionHookSession(t, "post-compact-stale-flag-cheap", func(llm.Request) llm.Response {
		n := summaries.Add(1)
		text := "[CONTEXT SUMMARY]\n## Progress\nfold-" + strconv.Itoa(int(n)) + "\n[END SUMMARY]"
		return llm.Response{Message: llm.Assistant(text)}
	})
	seedNumberedSessionHistory(t, s, 12)

	var seams atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterFoldSideEffectsFlush = func() {
			if seams.Add(1) != 1 {
				return // fold B's own flush: nothing to schedule
			}
			// Fold A's flush-start supersession check has already run and
			// judged A current. Publish B now, in the window before A's hook.
			if err := s.Compact(context.Background()); err != nil {
				t.Errorf("Compact (B): %v", err)
				return
			}
			bPublished.Store(true)
		}
	})

	// Fold A is the outermost Compact; its seam publishes B synchronously.
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact (A): %v", err)
	}
	if !bPublished.Load() {
		t.Fatal("fold B never published inside fold A's flush window")
	}

	post := readCompactionHookInputs(t, postPath)
	if len(post) != 1 {
		t.Fatalf("PostCompact fired %d time(s), want 1 (fold B's only): fold A's flush-start supersession answer was stale by the time its hook ran: %+v",
			len(post), post)
	}
	if !strings.Contains(post[0].CompactSummary, "fold-2") {
		t.Fatalf("compact_summary = %q, want the newest fold's summary", post[0].CompactSummary)
	}
}

// preCompactHookAdapter answers every hook prompt with output.
func preCompactHookAdapter(output string) *fakeAdapter {
	return newFakeAdapter("openai", agenttest.RepeatSteps(func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(output)}
	}, 8)...)
}

func sessionWithPreCompactHook(t *testing.T, matcher string, adapter *fakeAdapter) *Session {
	t.Helper()
	s := newTestSession(t)
	hookClient := llm.NewClient()
	hookClient.Register(adapter)
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreCompact, plugin.RegisteredHook{Matcher: matcher, Type: "prompt", Prompt: "compact"})
	s.hookRunner = runner
	return s
}

// A hook's user-facing message is a side effect of the fold winning
// publication, so it is delivered by the returned commit and by nothing else.
func TestPreCompactHookUserMessageIsDeliveredOnlyByCommit(t *testing.T) {
	const output = `{"systemMessage":"user-visible hook message","hookSpecificOutput":{"additionalContext":"model context"}}`
	hookWarnings := func(t *testing.T, commit bool) int {
		t.Helper()
		s := sessionWithPreCompactHook(t, "*", preCompactHookAdapter(output))
		collect := drainEventsLossless(s)
		history := makeSteeringSeed(2)
		records, run := s.runPreCompactHook(context.Background(), &history, triggerAuto, "")
		if len(records) != 1 || records[0].kind != events.SteeringKindPrecompactHook {
			t.Fatalf("records = %#v, want the hook's model context as one steering record", records)
		}
		if run == nil {
			t.Fatal("a hook user message produced no commit")
		}
		if commit {
			run()
		}
		s.Close()
		n := 0
		for _, ev := range collect() {
			if w, ok := ev.Data.(events.WarningData); ok && w.Message == "user-visible hook message" {
				n++
			}
		}
		return n
	}
	if got := hookWarnings(t, false); got != 0 {
		t.Fatalf("hook user message was delivered %d times before commit, want 0", got)
	}
	if got := hookWarnings(t, true); got != 1 {
		t.Fatalf("hook user message was delivered %d times by commit, want 1", got)
	}
}

// A hook's user-facing message from a compaction that wins publication is
// delivered once, when the fold lands.
func TestCompactDeliversThePreCompactHookUserMessageOnce(t *testing.T) {
	s := sessionWithPreCompactHook(t, "*", preCompactHookAdapter(`{"systemMessage":"user-visible hook message"}`))
	collect := drainEventsLossless(s)
	seedSessionHistory(t, s, 14)
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	n := 0
	for _, ev := range collect() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "user-visible hook message" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("hook user message delivered %d times by a winning compaction, want 1", n)
	}
}

// A fold reports one context-compaction event per layer, but its PreCompact
// hook runs once, and events that are not compactions pass straight through.
func TestFoldRunsThePreCompactHookOnceAndPassesOtherEventsThrough(t *testing.T) {
	adapter := preCompactHookAdapter(`{}`)
	s := sessionWithPreCompactHook(t, "*", adapter)
	collect := drainEventsLossless(s)
	history := makeSteeringSeed(2)
	_, emit, flush, _ := s.compactionEmitFunc(context.Background(), &history)
	emit(events.EventWarning, events.WarningData{Message: "unrelated-warning"})
	emit(events.EventContextCompaction, events.ContextCompactionData{})
	emit(events.EventContextCompaction, events.ContextCompactionData{})
	flush()
	s.Close()
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("PreCompact hook ran %d times for one fold, want 1", got)
	}
	passedThrough := 0
	for _, ev := range collect() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "unrelated-warning" {
			passedThrough++
		}
	}
	if passedThrough != 1 {
		t.Fatalf("unrelated warning emitted %d times, want 1", passedThrough)
	}
}

// indexOfSteering returns the index of the first TurnSteering turn whose text
// contains substr, or -1 if not found.
func indexOfSteering(history []schema.Turn, substr string) int {
	for i, t := range history {
		if t.Kind == schema.TurnSteering && strings.Contains(t.Message.Text(), substr) {
			return i
		}
	}
	return -1
}

// kindOfSteeringRecord returns the kind of the first record whose text
// contains substr, or "" if none match.
func kindOfSteeringRecord(records []steeringTurnRecord, substr string) string {
	for _, r := range records {
		if strings.Contains(r.text, substr) {
			return r.kind
		}
	}
	return ""
}

const (
	preCompactNote = "REMEMBER: do X"
	preCompactGoal = "Ship the feature"
)

func preCompactNoteAndGoal(t *testing.T) (*Session, []schema.Turn) {
	t.Helper()
	s := newTestSession(t)
	s.setPinnedNote(preCompactNote)
	s.getOrCreateGoalStore().Set(preCompactGoal, time.Now())
	return s, makeSteeringSeed(4)
}

// TestRunPreCompactHook_HandsOffNoteBeforeObjective verifies that when both a
// pinned note and an active goal are set, runPreCompactHook appends a note
// steering turn that (a) is present, and (b) precedes the goal objective turn
// so the objective stays in the trailing/strongest-recency position. The
// note's actual clearing is staged into the returned commit (a losing fold
// must not have already consumed it) rather than happening eagerly inside
// the hook call — this asserts BOTH that the note survives until commit
// runs, and that it's gone once commit does.
func TestRunPreCompactHook_HandsOffNoteBeforeObjective(t *testing.T) {
	t.Parallel()
	s, hist := preCompactNoteAndGoal(t)
	_, commit := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	noteIdx := indexOfSteering(hist, preCompactNote)
	goalIdx := indexOfSteering(hist, preCompactGoal)
	if noteIdx < 0 {
		t.Fatal("note not handed off")
	}
	if goalIdx < 0 {
		t.Fatal("goal objective not injected by runPreCompactHook")
	}
	if noteIdx >= goalIdx {
		t.Fatal("note must precede the goal objective (objective stays trailing)")
	}
	if s.pinnedNote() == "" {
		t.Fatal("note must NOT be cleared before commit runs — a losing fold must be able to leave it intact")
	}
	if commit == nil {
		t.Fatal("expected a non-nil commit: the hook consumed a pinned note, so there's a deferred side effect to commit")
	}
	commit()
	if s.pinnedNote() != "" {
		t.Fatalf("note must be cleared once commit runs (the one-shot handoff), still have %q", s.pinnedNote())
	}
}

// TestRunPreCompactHook_HandoffIsOneShot verifies the note is consumed by the
// compaction it rides on: once a hook pass's commit runs (simulating that
// fold winning publication), a second hook pass (no new note set) injects
// nothing, leaving exactly one handoff turn.
func TestRunPreCompactHook_HandoffIsOneShot(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote(preCompactNote)
	hist := makeSteeringSeed(4)
	_, commit := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")
	if commit == nil {
		t.Fatal("expected a non-nil commit from the first pass")
	}
	commit()
	_, commit = s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")
	if commit != nil {
		t.Fatal("second pass found no pinned note (already committed-cleared) — expected a nil commit, nothing to defer")
	}
	requireNoteHandoffs(t, hist, preCompactNote, 1)
}

// TestRunPreCompactHook_StampsEachSourceItsOwnKind is the plugin-less case
// (no hookRunner): runPreCompactHook merges the pinned-note handoff and the
// goal objective into one messages slice, and each record must carry the kind
// of the source that produced it.
func TestRunPreCompactHook_StampsEachSourceItsOwnKind(t *testing.T) {
	t.Parallel()
	s, hist := preCompactNoteAndGoal(t)
	records, _ := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	if got := kindOfSteeringRecord(records, preCompactNote); got != events.SteeringKindNoteHandoff {
		t.Errorf("note handoff kind = %q, want %q", got, events.SteeringKindNoteHandoff)
	}
	if got := kindOfSteeringRecord(records, preCompactGoal); got != events.SteeringKindGoalObjective {
		t.Errorf("goal objective kind = %q, want %q", got, events.SteeringKindGoalObjective)
	}
	for _, r := range records {
		if r.kind == events.SteeringKindPrecompactHook {
			t.Errorf("no plugin ran, but record %q was stamped %q", r.text, events.SteeringKindPrecompactHook)
		}
	}
}

// TestRunPreCompactHook_PersistsKindOnTheTurn verifies runPreCompactHook sets
// schema.Turn.SteeringKind on the turns it appends directly to hist — not
// only on the steeringTurnRecord.kind used for the live emit — so a reload
// labels a pre-compact steering turn the same way the live transcript did
// (this direct-append site bypasses the
// steerKind/consumeSteeringMessage queue path that already persisted its
// kind).
func TestRunPreCompactHook_PersistsKindOnTheTurn(t *testing.T) {
	t.Parallel()
	s, hist := preCompactNoteAndGoal(t)
	s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	noteIdx := indexOfSteering(hist, preCompactNote)
	goalIdx := indexOfSteering(hist, preCompactGoal)
	if noteIdx < 0 || goalIdx < 0 {
		t.Fatal("expected both note and goal steering turns in history")
	}
	if got := hist[noteIdx].SteeringKind; got != events.SteeringKindNoteHandoff {
		t.Errorf("note turn SteeringKind = %q, want %q", got, events.SteeringKindNoteHandoff)
	}
	if got := hist[goalIdx].SteeringKind; got != events.SteeringKindGoalObjective {
		t.Errorf("goal turn SteeringKind = %q, want %q", got, events.SteeringKindGoalObjective)
	}
}

// TestRunPreCompactHook_PluginModelContextKeepsPrecompactHookKind verifies
// the one source of the three that legitimately keeps the precompact-hook
// kind: a plugin PreCompact hook's ModelContext output.
func TestRunPreCompactHook_PluginModelContextKeepsPrecompactHookKind(t *testing.T) {
	t.Parallel()
	s := sessionWithPreCompactHook(t, "*", newFakeAdapter("openai", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"hookSpecificOutput":{"additionalContext":"plugin context"}}`)}
	}))

	hist := makeSteeringSeed(2)
	records, _ := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	if got := kindOfSteeringRecord(records, "plugin context"); got != events.SteeringKindPrecompactHook {
		t.Errorf("plugin ModelContext kind = %q, want %q", got, events.SteeringKindPrecompactHook)
	}
}

// TestEmitSteeringTurnRecords_EmitsPerRecordKind pins the mechanism:
// emitSteeringTurnRecords must emit each record's OWN kind, not one constant
// shared across the whole batch. Uses
// collectEvents (session_parity_test.go) rather than reading s.Events()
// directly since NewSession itself emits onto the channel (SESSION_START)
// before this test's own sends, so a fixed read-order assumption would pick
// up the wrong event.
func TestEmitSteeringTurnRecords_EmitsPerRecordKind(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	evs, mu, doneCh := collectEvents(s)

	hist := []schema.Turn{}
	records := appendSteeringMessagesToHistory(&hist, []preCompactMessage{
		{text: "hook context", kind: events.SteeringKindPrecompactHook},
		{text: "note handoff", kind: events.SteeringKindNoteHandoff},
		{text: "goal objective", kind: events.SteeringKindGoalObjective},
	})
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3", len(records))
	}
	s.emitSteeringTurnRecords(records)
	s.Close()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	got := map[string]string{}
	for _, ev := range *evs {
		if data, ok := ev.Data.(events.SteeringInjectedData); ok {
			got[data.Text] = data.Kind
		}
	}
	want := map[string]string{
		"hook context":   events.SteeringKindPrecompactHook,
		"note handoff":   events.SteeringKindNoteHandoff,
		"goal objective": events.SteeringKindGoalObjective,
	}
	for text, wantKind := range want {
		if got[text] != wantKind {
			t.Errorf("emitted kind for %q = %q, want %q", text, got[text], wantKind)
		}
	}
}

// The pre-compact hook appends steering (here the pinned note's handoff) after
// the checkpoint folds and before the summarizer runs, so the summarizer folds
// turns the checkpoint left in its preserved tail. A hold among those turns is
// the human partner's message too: the summary carries it verbatim even when
// the model's reply drops it (#4173).
func TestCompact_SummaryCarriesPartnerMessagesTheHookPushedIntoTheFold(t *testing.T) {
	t.Parallel()
	const hold = "don't publish until I say so"
	s := newScriptedSummaryCompactSession(t, "hook-fold-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nDone")}
	})
	seedNumberedSessionHistory(t, s, 12)
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(hold)))
	for i := range 5 {
		s.history = append(s.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("work %d", i))))
	}
	s.mu.Unlock()
	s.setPinnedNote("REMEMBER: the release checklist")

	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	history := currentHistory(t, s)
	if len(history) == 0 || history[0].Kind != schema.TurnSummary {
		t.Fatalf("history does not start with a summary: %d turns", len(history))
	}
	for _, turn := range history[1:] {
		if turn.Message.Text() == hold {
			t.Fatalf("the hold stayed a raw preserved turn, so the summarizer did not fold it")
		}
	}
	if !strings.Contains(history[0].Message.Text(), hold) {
		t.Fatalf("the hold is gone from the model's context after compaction:\n%s", history[0].Message.Text())
	}
}

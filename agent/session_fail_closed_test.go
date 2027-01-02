package agent

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testperm"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// servedEvents makes s a served session (a daemon's authoritative event
// consumer) and records its events.
type servedEvents struct {
	mu      sync.Mutex
	events  []events.SessionEvent
	drained chan struct{}
}

func serveFailClosedSession(s *Session) *servedEvents {
	served := &servedEvents{drained: make(chan struct{})}
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		served.mu.Lock()
		served.events = append(served.events, ev)
		served.mu.Unlock()
	}, func() { close(served.drained) })
	return served
}

// settle closes the session and returns every event it emitted.
//
// A close that spends the whole budget did not finish inside it; the known
// hang mode is an abandoned join, and the drain cannot tell: an abandoned
// join still closes the event stream, so settle would otherwise return
// green with the join's goroutine stranded.
func (e *servedEvents) settle(t testing.TB, s *Session) []events.SessionEvent {
	t.Helper()
	closeCtx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	s.close(closeCtx, closeOptions{cleanupEnv: true})
	if err := closeCtx.Err(); err != nil {
		t.Fatalf("the session close spent its whole budget: %v", err)
	}
	testwait.Receive(t, "the served session's events to drain", e.drained)
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]events.SessionEvent(nil), e.events...)
}

func failClosedDiagnostics(evs []events.SessionEvent) int {
	count := 0
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok && ev.Kind == events.EventError && data.Cause != nil && data.Cause.Kind == failClosedCause {
			count++
		}
	}
	return count
}

func countKind(evs []events.SessionEvent, kind events.EventKind) int {
	count := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			count++
		}
	}
	return count
}

func newFailClosedSession(t *testing.T, fault func(string) error) (*Session, *agenttest.ExecutionAdapter) {
	t.Helper()
	return newFailClosedSessionWithClock(t, fault, nil)
}

// newFailClosedSessionWithClock is newFailClosedSession with an injectable
// clock, set at construction: the durability-retry tests need the session's
// own clock to be the fake one from the start, since a background timer that
// captured clock.Real() before a later `s.clock = clk` swap would park on the
// wrong clock and desync a test's BlockUntil/Advance driving. A nil clk keeps
// the ordinary real-clock default.
func newFailClosedSessionWithClock(t *testing.T, fault func(string) error, clk clock.Clock) (*Session, *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	cfg := SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:         func(context.Context, time.Duration) error { return nil },
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, sessionInitFault: fault},
	}
	if clk != nil {
		cfg.clock = clk
	}
	s := newSession(t, withClient(client), withConfig(cfg))
	return s, adapter
}

// A served session whose transcript could not be created refuses its input,
// with one diagnostic, however often input arrives.
func TestAServedSessionWithNoTranscriptFailsClosed(t *testing.T) {
	s, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	served := serveFailClosedSession(s)
	for range 2 {
		if _, err := s.ProcessInput(context.Background(), "hello", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
			t.Fatalf("input on a failed-closed session = %v, want the fail-closed refusal", err)
		}
	}
	evs := served.settle(t, s)
	if got := failClosedDiagnostics(evs); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
	if countKind(evs, events.EventUserInput) != 0 {
		t.Fatal("a failed-closed session ran an input")
	}
}

// entryRefusingFs is the real filesystem whose files refuse, writing
// nothing, every write of an entry of kind until healed is set (never, for a
// nil healed): that append records nothing and leaves the writer usable, and
// every other entry records as usual.
type entryRefusingFs struct {
	afero.Fs
	kind   schema.TurnKind
	healed *atomic.Bool
}

func (fs entryRefusingFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return entryRefusingFile{File: f, marker: []byte(`"kind":"` + string(fs.kind) + `"`), healed: fs.healed}, nil
}

type entryRefusingFile struct {
	afero.File
	marker []byte
	healed *atomic.Bool
}

func (f entryRefusingFile) Write(p []byte) (int, error) {
	if bytes.Contains(p, f.marker) && (f.healed == nil || !f.healed.Load()) {
		return 0, syscall.ENOSPC
	}
	return f.File.Write(p)
}

// toolResultsTearingFs is the real filesystem whose files write only half of
// a TOOL_RESULTS entry and then fail: the partial line poisons the writer.
type toolResultsTearingFs struct{ afero.Fs }

func (fs toolResultsTearingFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return toolResultsTearingFile{File: f}, nil
}

type toolResultsTearingFile struct{ afero.File }

func (f toolResultsTearingFile) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"kind":"TOOL_RESULTS"`)) {
		n, _ := f.File.Write(p[:len(p)/2])
		return n, errors.New("injected torn write")
	}
	return f.File.Write(p)
}

// tearToolResults swaps s's writer for one on the same file that tears its
// TOOL_RESULTS appends.
func tearToolResults(t *testing.T, s *Session) *transcript.Writer {
	t.Helper()
	w, _, err := transcript.OpenWriterForSessionWithFS(toolResultsTearingFs{Fs: afero.NewOsFs()}, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	previous := s.transcript
	s.transcript = w
	s.mu.Unlock()
	t.Cleanup(func() { _ = previous.Close() })
	return w
}

// A real append that tears its line poisons the writer: a served session
// fails closed, once, and refuses what comes next.
func TestAPoisonedWriterFailsAServedSessionClosed(t *testing.T) {
	s, adapter := newFailClosedSessionWithClock(t, nil, agenttest.NewFakeClock())
	served := serveFailClosedSession(s)
	w := tearToolResults(t, s)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(false, "working"), nil
	})
	if _, err := s.ProcessInput(context.Background(), "tear", nil); err == nil {
		t.Fatal("the input completed on a poisoned transcript")
	}
	if !w.Poisoned() {
		t.Fatal("setup: the torn write did not poison the writer")
	}
	if _, err := s.ProcessInput(context.Background(), "again", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("input after the poisoning = %v, want the fail-closed refusal", err)
	}
	if got := failClosedDiagnostics(served.settle(t, s)); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// refuseCommunicateEntries swaps s's writer for one on the same file whose
// COMMUNICATE appends fail.
func refuseCommunicateEntries(t *testing.T, s *Session) {
	t.Helper()
	refuseEntries(t, s, schema.TurnCommunicate)
}

// refuseEntries swaps s's writer for one on the same file whose appends of
// kind fail.
func refuseEntries(t *testing.T, s *Session, kind schema.TurnKind) {
	t.Helper()
	refuseEntriesUntil(t, s, kind, nil)
}

// refuseEntriesUntil is refuseEntries for a disk that takes the entries again
// once healed is set.
func refuseEntriesUntil(t *testing.T, s *Session, kind schema.TurnKind, healed *atomic.Bool) {
	t.Helper()
	useTranscriptDisk(t, s, entryRefusingFs{Fs: afero.NewOsFs(), kind: kind, healed: healed})
}

// useTranscriptDisk swaps s's writer for one on the same file of disk.
func useTranscriptDisk(t *testing.T, s *Session, disk afero.Fs) {
	t.Helper()
	w, _, err := transcript.OpenWriterForSessionWithFS(disk, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	previous := s.transcript
	s.transcript = w
	s.mu.Unlock()
	t.Cleanup(func() { _ = previous.Close() })
}

// A served session with no transcript refuses a client turn at its claim, and
// shows its one diagnostic there too: the claim path runs no turn loop.
func TestAFailedClosedSessionAnnouncesAtAClientClaim(t *testing.T) {
	s, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	served := serveFailClosedSession(s)
	s.SetClientMutationStartWakeFunc(func() {})
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-on-a-dead-transcript", ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ProcessClientMutationStart(context.Background(), nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("claim on a failed-closed session = %v, want the fail-closed refusal", err)
	}
	if got := failClosedDiagnostics(served.settle(t, s)); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// A communicate message whose entry is not recorded is never announced: the
// served session fails closed, and the running execution is interrupted.
func TestAnUnrecordedCommunicateFailsAServedSessionClosed(t *testing.T) {
	s, adapter := newFailClosedSessionWithClock(t, nil, agenttest.NewFakeClock())
	served := serveFailClosedSession(s)
	refuseCommunicateEntries(t, s)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "never delivered"), nil
	})
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err == nil {
		t.Fatal("the input completed after its communicate was not recorded")
	}
	if _, err := s.ProcessInput(context.Background(), "again", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("input after failing closed = %v, want the fail-closed refusal", err)
	}
	evs := served.settle(t, s)
	if got := countKind(evs, events.EventCommunicate); got != 0 {
		t.Fatalf("%d communicate events announced a message the transcript never recorded", got)
	}
	if got := failClosedDiagnostics(evs); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// Failing closed interrupts the execution that is running.
func TestFailingClosedInterruptsTheRunningExecution(t *testing.T) {
	s, adapter := newFailClosedSession(t, nil)
	served := serveFailClosedSession(s)
	inCall := make(chan struct{})
	adapter.Script(func(ctx context.Context) (llm.Response, error) {
		close(inCall)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	})
	processed := make(chan error, 1)
	go func() {
		_, err := s.ProcessInput(context.Background(), "long", nil)
		processed <- err
	}()
	<-inCall
	s.failClosed(errors.New("writer poisoned"))
	if err := <-processed; err == nil {
		t.Fatal("the running execution completed after the session failed closed")
	}
	evs := served.settle(t, s)
	if got := failClosedDiagnostics(evs); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// A communicate that lands after the session closed its transcript (a turn
// finishing while the session shuts down) is not a writer failure: nothing
// fails closed, and the unrecorded message is not announced either --
// history would otherwise show a message the transcript never has.
func TestACommunicateAfterTheTranscriptClosedDoesNotFailClosed(t *testing.T) {
	s, adapter := newFailClosedSession(t, nil)
	served := serveFailClosedSession(s)
	adapter.Script(func(context.Context) (llm.Response, error) {
		if err := s.attachedTranscript().Close(); err != nil {
			t.Error(err)
		}
		return agenttest.CommunicateResponse(true, "after close"), nil
	})
	_, _ = s.ProcessInput(context.Background(), "talk", nil)
	evs := served.settle(t, s)
	if got := failClosedDiagnostics(evs); got != 0 {
		t.Fatalf("%d fail-closed diagnostics for a closed transcript, want 0", got)
	}
	if got := countKind(evs, events.EventCommunicate); got != 0 {
		t.Fatalf("%d communicate events announced a message the closed writer never recorded", got)
	}
}

// A served session with no transcript defensively fails closed if
// deliverCommunicate is ever reached directly, even though admission (the
// create-failure check in failClosedOnUnhealthyTranscript) already refuses
// every input before any turn runs, so this path is not reachable through
// ProcessInput today (TestAServedSessionWithNoTranscriptFailsClosed). Pinned
// so deliverCommunicate stays correct on its own, independent of its callers.
func TestDeliverCommunicateFailsClosedWithNoTranscript(t *testing.T) {
	s, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	served := serveFailClosedSession(s)
	if s.attachedTranscript() != nil {
		t.Fatal("setup: expected no writer")
	}
	if err := s.deliverCommunicate(events.CommunicateData{CallID: "comm-no-writer", EndTurn: true, Message: "lost"}); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("deliverCommunicate with no writer = %v, want the fail-closed refusal", err)
	}
	evs := served.settle(t, s)
	if got := countKind(evs, events.EventCommunicate); got != 0 {
		t.Fatalf("%d communicate events announced with no writer to record them", got)
	}
	if got := failClosedDiagnostics(evs); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// A COMMUNICATE that reaches delivery after the session already failed
// closed -- the running execution was cancelled but the tool call was
// mid-flight -- is refused immediately, without a second attempt to record
// or a second diagnostic.
func TestDeliverCommunicateAfterAlreadyFailedClosedDoesNotReannounce(t *testing.T) {
	s, _ := newFailClosedSession(t, nil)
	served := serveFailClosedSession(s)
	s.failClosed(errors.New("earlier cause"))
	if err := s.deliverCommunicate(events.CommunicateData{CallID: "comm-late", EndTurn: true, Message: "too late"}); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("deliverCommunicate on an already failed-closed session = %v, want the fail-closed refusal", err)
	}
	evs := served.settle(t, s)
	if got := countKind(evs, events.EventCommunicate); got != 0 {
		t.Fatalf("%d communicate events announced after the session failed closed", got)
	}
	if got := failClosedDiagnostics(evs); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1 (no re-announce)", got)
	}
}

// trackExecutionCancel's cleanup only clears its own tracked cancel: a
// finishing execution overlapping a newer one must not clear the newer
// execution's cancel out from under it, or a later failClosed could not
// interrupt the run still in flight.
func TestTrackExecutionCancelDoesNotClearANewerExecutionsCancel(t *testing.T) {
	s, _ := newFailClosedSession(t, nil)
	served := serveFailClosedSession(s)
	var firstCancelled, secondCancelled bool
	stopFirst := s.trackExecutionCancel(func() { firstCancelled = true })
	stopSecond := s.trackExecutionCancel(func() { secondCancelled = true })
	stopFirst() // the first execution finishes while the second still runs
	s.failClosed(errors.New("writer poisoned"))
	if firstCancelled {
		t.Fatal("the finished execution's own cancel ran")
	}
	if !secondCancelled {
		t.Fatal("failClosed did not cancel the newer execution still tracked")
	}
	stopSecond()
	served.settle(t, s)
}

// An unserved session keeps today's behavior: the message is announced and
// no fail-closed diagnostic appears.
func TestAnUnservedSessionDeliversAnUnrecordedCommunicate(t *testing.T) {
	s, adapter := newFailClosedSession(t, nil)
	evs := drainEvents(s)
	refuseCommunicateEntries(t, s)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "delivered anyway"), nil
	})
	_, _ = s.ProcessInput(context.Background(), "talk", nil)
	s.Close()
	got := evs()
	if countKind(got, events.EventCommunicate) != 1 || failClosedDiagnostics(got) != 0 {
		t.Fatalf("communicate events %d, fail-closed diagnostics %d; want 1 and 0", countKind(got, events.EventCommunicate), failClosedDiagnostics(got))
	}
}

// A completion entry that is not recorded fails a served session closed, as
// an unrecorded COMMUNICATE does: a turn's terminal status is never lost.
func TestAnUnrecordedCompletionFailsAServedSessionClosed(t *testing.T) {
	s, adapter := newFailClosedSessionWithClock(t, nil, agenttest.NewFakeClock())
	served := serveFailClosedSession(s)
	refuseEntries(t, s, schema.TurnCompletion)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "done"), nil
	})
	_, _ = s.ProcessInput(context.Background(), "finish", nil)
	if _, err := s.ProcessInput(context.Background(), "again", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("input after an unrecorded completion = %v, want the fail-closed refusal", err)
	}
	if got := failClosedDiagnostics(served.settle(t, s)); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// wakeCounter counts the wakes a session sends its daemon.
type wakeCounter struct{ sent atomic.Int32 }

func countWakes(s *Session) *wakeCounter {
	wakes := &wakeCounter{}
	wake := func() { wakes.sent.Add(1) }
	s.SetClientMutationStartWakeFunc(wake)
	s.SetPendingUserInputWakeFunc(wake)
	return wakes
}

func acceptQueued(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: clientMutationInput(id, nil, nil)}); err != nil {
		t.Error(err)
	}
}

// A served session whose disk refused a turn's completion admits no later turn
// until that completion is recorded, and is not busy meanwhile. Once the disk
// takes it, the completion lands with the status the turn ended with, ahead of
// every later entry, and the messages accepted meanwhile run without another
// client action.
func TestAStoppedSessionResumesOnceItsCompletionIsRecorded(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	var wakes atomic.Int32
	s.SetPendingUserInputWakeFunc(func() { wakes.Add(1) })
	s.SetClientMutationStartWakeFunc(func() { wakes.Add(1) })
	var healed atomic.Bool
	refuseEntriesUntil(t, s, schema.TurnCompletion, &healed)
	adapter.Script(func(context.Context) (llm.Response, error) {
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "queued", ExpectedInstanceID: s.ID(),
			Input: []appwire.InputItem{{Type: "text", Text: "queued"}},
		}); err != nil {
			t.Error(err)
		}
		return agenttest.CommunicateResponse(true, "answered"), nil
	})

	acceptStart(t, s, "stopped")
	_ = runAcceptedInput(s)
	acceptStart(t, s, "follow-up")
	requireStopped := func(when string) {
		t.Helper()
		if err := runAcceptedInput(s); !errors.Is(err, ErrTranscriptFailedClosed) {
			t.Fatalf("%s: a later turn was admitted ahead of an unrecorded completion: %v", when, err)
		}
		if state := s.WireState(); !appwire.IsRestingThreadStatus(state) {
			t.Errorf("%s: a session that runs nothing reports %q", when, state)
		}
	}
	requireStopped("disk full")
	for range 4 {
		clk.Advance(backoff.MaxDelay)
		clk.Drain()
		requireStopped("disk still full")
	}

	wakes.Store(0)
	healed.Store(true)
	clk.Advance(backoff.MaxDelay)
	clk.Drain()
	if wakes.Load() == 0 {
		t.Fatal("the disk takes the completion again, but nothing woke the accepted messages")
	}
	if err := runAcceptedInput(s); err != nil {
		t.Fatalf("the accepted messages did not run once the disk recovered: %v", err)
	}

	evs := served.settle(t, s)
	for _, ev := range evs {
		if end, ok := ev.Data.(events.SessionEndData); ok {
			if !appwire.IsRestingThreadStatus(end.State) {
				t.Errorf("the stopped turn's end announced %q while nothing could run", end.State)
			}
			break
		}
	}
	order, spans := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	var executions []string
	for _, turnID := range order {
		if span := spans[turnID]; span[0].TurnKind == schema.TurnSpanExecution {
			sessiontest.RequireExecution(t, span, schema.TurnCompleted)
			executions = append(executions, turnID)
		}
	}
	if len(executions) != 3 {
		t.Fatalf("%d turns ran, want the stopped one and each accepted message once", len(executions))
	}
	if got := failClosedDiagnostics(evs); got != 1 {
		t.Fatalf("%d fail-closed diagnostics for one stop, want 1", got)
	}
}

// The disk refuses both ends of an answered turn, the store's and the
// transcript's, and the store recovers first. The turn does not run again, and
// the messages accepted before and during the stop run once each behind it, in
// the order they were accepted.
func TestMessagesAcceptedDuringAStopRunOnceBehindItsTurn(t *testing.T) {
	for name, queued := range map[string]bool{"behind a start": false, "behind a queued message": true} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			var healed, storeFull atomic.Bool
			refuseEntriesUntil(t, s, schema.TurnCompletion, &healed)
			if err := s.ensureClientMutationStore(); err != nil {
				t.Fatal(err)
			}
			store, err := mutationstore.New(fullDiskFs{Fs: afero.NewOsFs(), full: &storeFull}, s.stateDir, s.id, mutationstore.Faults{})
			if err != nil {
				t.Fatal(err)
			}
			s.clientMutations = store
			calls := 0
			adapter.Script(func(context.Context) (llm.Response, error) {
				calls++
				acceptQueued(t, s, "before the stop")
				storeFull.Store(true)
				return agenttest.CommunicateResponse(true, "answered"), nil
			})
			for range 4 {
				adapter.Script(func(context.Context) (llm.Response, error) {
					calls++
					return agenttest.CommunicateResponse(true, "answered"), nil
				})
			}
			if queued {
				acceptQueued(t, s, "stopped")
			} else {
				acceptStart(t, s, "stopped")
			}
			_ = runAcceptedInput(s)
			storeFull.Store(false)
			acceptStart(t, s, "during the stop")
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if err := runAcceptedInput(s); !errors.Is(err, ErrTranscriptFailedClosed) || calls != 1 {
				t.Fatalf("input before the transcript recovered = %v after %d model calls, want the fail-closed refusal after one", err, calls)
			}
			wakes.sent.Store(0)
			healed.Store(true)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if wakes.sent.Load() == 0 {
				t.Error("the stop ended, but nothing woke the messages that waited")
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("the waiting messages did not run once the disk recovered: %v", err)
			}
			acceptStart(t, s, "after the stop")
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("a message sent after the stop did not run: %v", err)
			}
			served.settle(t, s)
			order, spans := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
			var ran []string
			for _, turnID := range order {
				span := spans[turnID]
				if span[0].TurnKind != schema.TurnSpanExecution {
					continue
				}
				sessiontest.RequireExecution(t, span, schema.TurnCompleted)
				for _, entry := range span {
					switch entry.Kind {
					case schema.TurnUserInput:
						ran = append(ran, entry.Message.Text())
					case schema.TurnReopen:
						t.Errorf("turn %s was reopened", turnID)
					}
				}
			}
			if want := []string{"stopped", "before the stop", "during the stop", "after the stop"}; !slices.Equal(ran, want) || calls != len(want) {
				t.Errorf("turns ran for %q with %d model calls, want one each for %q", ran, calls, want)
			}
		})
	}
}

// A subagent that finishes during a turn the disk cuts short leaves its report
// parked: the stopped session takes none, and the report's own wake is spent on
// that turn. The end of the stop wakes the session for it, with no message
// waiting.
func TestADeliveryParkedInAStoppedTurnWakesTheSession(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	var healed atomic.Bool
	refuseEntriesUntil(t, s, schema.TurnCommunicate, &healed)
	var notified atomic.Int32
	s.SetNotifyFunc(func() { notified.Add(1) })
	adapter.Script(func(context.Context) (llm.Response, error) {
		s.enqueueDelegateDelivery(delegateDeliveryPlan{inlineOnly: true})
		return agenttest.CommunicateResponse(true, "answered"), nil
	})
	acceptStart(t, s, "stopped")
	_ = runAcceptedInput(s)
	if s.failedClosedRefusal() == nil || !s.hasPendingDelegateDeliveries() {
		t.Fatal("setup: the turn did not stop the session with a delivery parked")
	}

	notified.Store(0)
	healed.Store(true)
	clk.Advance(backoff.MaxDelay)
	clk.Drain()
	if notified.Load() == 0 {
		t.Error("the stop ended, but nothing woke the session for the parked delivery")
	}
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if s.hasPendingDelegateDeliveries() {
		t.Error("the wake left the delivery parked")
	}
	served.settle(t, s)
}

// fullDiskFs is the real filesystem on a disk that takes no byte while full is
// set.
type fullDiskFs struct {
	afero.Fs
	full *atomic.Bool
}

func (fs fullDiskFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return fullDiskFile{File: f, full: fs.full}, nil
}

type fullDiskFile struct {
	afero.File
	full *atomic.Bool
}

func (f fullDiskFile) Write(p []byte) (int, error) {
	if f.full.Load() {
		return 0, syscall.ENOSPC
	}
	return f.File.Write(p)
}

// messagesOnDisk is the client-mutation state s's state directory holds.
func messagesOnDisk(t *testing.T, s *Session) mutationstore.Snapshot {
	t.Helper()
	stored, err := mutationstore.New(afero.NewOsFs(), s.stateDir, s.ID(), mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	return stored.Snapshot()
}

// A turn whose final answer is recorded is over, whatever the disk refuses to
// record after it: the model is not asked again, once the disk takes writes the
// turn holds its one completion and its message is settled, and the message
// that waited runs next. No client and no restart takes part.
func TestAnAnsweredTurnIsOverWhateverTheDiskRefusesNext(t *testing.T) {
	bareReply := func(context.Context) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant("the answer"), Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, nil
	}
	answer := toolRound(sayCall("c1", "the answer", schema.CommunicateNextSendAndEndTurn))
	for name, tc := range map[string]struct {
		round func(context.Context) (llm.Response, error)
		// last is the last entry recorded before the disk is full.
		last func(schema.Turn) bool
		// transcriptSpared is a disk that refuses the message's record alone.
		transcriptSpared bool
		queued           bool
	}{
		"everything after the answer":                     {round: answer, last: recordedMessage("c1")},
		"everything after the answer to a queued message": {round: answer, last: recordedMessage("c1"), queued: true},
		"everything after the tool result":                {round: answer, last: recordedKind(schema.TurnToolResults)},
		"everything after a reply without a tool call":    {round: bareReply, last: recordedKind(schema.TurnAssistant)},
		"the settlement of the message":                   {round: answer, last: recordedMessage("c1"), transcriptSpared: true},
		"the settlement of a queued message":              {round: answer, last: recordedMessage("c1"), transcriptSpared: true, queued: true},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			var full atomic.Bool
			disk := fullDiskFs{Fs: afero.NewOsFs(), full: &full}
			if err := s.ensureClientMutationStore(); err != nil {
				t.Fatal(err)
			}
			store, err := mutationstore.New(disk, s.stateDir, s.id, mutationstore.Faults{})
			if err != nil {
				t.Fatal(err)
			}
			s.clientMutations = store
			if !tc.transcriptSpared {
				useTranscriptDisk(t, s, disk)
			}
			s.SetTranscriptRecordedFunc(func(rec transcript.Record) {
				if tc.last(rec.Turn) {
					full.Store(true)
				}
			})
			calls := 0
			adapter.Script(func(ctx context.Context) (llm.Response, error) {
				calls++
				acceptQueued(t, s, "waiting")
				return tc.round(ctx)
			})
			for range 3 {
				adapter.Script(func(context.Context) (llm.Response, error) {
					calls++
					return agenttest.CommunicateResponse(true, "the next answer"), nil
				})
			}
			if tc.queued {
				acceptQueued(t, s, "answered")
			} else {
				acceptStart(t, s, "answered")
			}
			_ = runAcceptedInput(s)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			_ = runAcceptedInput(s)
			if calls != 1 {
				t.Fatalf("%d model calls on a full disk, want the answered turn's one", calls)
			}

			s.SetTranscriptRecordedFunc(nil)
			wakes.sent.Store(0)
			full.Store(false)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if wakes.sent.Load() == 0 {
				t.Error("the disk takes writes again, but nothing woke the waiting message")
			}
			if _, pending := messagesOnDisk(t, s).PendingExecutions["answered"]; pending {
				t.Error("the store still owes the answered message a run")
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("the waiting message did not run once the disk recovered: %v", err)
			}
			if calls != 2 {
				t.Errorf("%d model calls, want one for each message", calls)
			}
			served.settle(t, s)
			order, spans := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
			executions := 0
			for _, turnID := range order {
				span := spans[turnID]
				if span[0].TurnKind != schema.TurnSpanExecution {
					continue
				}
				executions++
				sessiontest.RequireExecution(t, span, schema.TurnCompleted)
				if slices.ContainsFunc(span, recordedKind(schema.TurnReopen)) {
					t.Errorf("turn %s was reopened", turnID)
				}
			}
			if executions != 2 {
				t.Errorf("%d turns ran, want one for each message", executions)
			}
		})
	}
}

// stopOnAFullDisk runs an accepted message whose turn stops s before it could
// record an answer: the disk of the transcript and that of the store are full
// from then on, and another message waits. It returns the two disks' states.
func stopOnAFullDisk(t *testing.T, s *Session, adapter *agenttest.ExecutionAdapter) (transcriptFull, storeFull *atomic.Bool) {
	t.Helper()
	transcriptFull, storeFull = &atomic.Bool{}, &atomic.Bool{}
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	store, err := mutationstore.New(fullDiskFs{Fs: afero.NewOsFs(), full: storeFull}, s.stateDir, s.id, mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: transcriptFull})
	adapter.Script(func(context.Context) (llm.Response, error) {
		acceptQueued(t, s, "waiting")
		transcriptFull.Store(true)
		storeFull.Store(true)
		return agenttest.CommunicateResponse(true, "answered"), nil
	})
	acceptStart(t, s, "stopped")
	_ = runAcceptedInput(s)
	if s.failedClosedRefusal() == nil {
		t.Fatal("setup: the full disk did not stop the session")
	}
	return transcriptFull, storeFull
}

// requireStoppedTurnWentOn checks the transcript of a session that
// stopOnAFullDisk stopped: the stopped turn went on once and was answered, and
// the message behind it had its own turn after it.
func requireStoppedTurnWentOn(t *testing.T, s *Session) {
	t.Helper()
	if ran := messageTurns(t, s, "stopped", "waiting"); !slices.Equal(ran, []string{"stopped", "waiting"}) {
		t.Errorf("the messages ran as %v, want each once and in order", ran)
	}
	turns := transcriptTurnsOf(t, s)
	stopped := firstInputTurn(t, turns)
	var reopened []string
	for _, turn := range turns {
		if turn.Kind == schema.TurnReopen {
			reopened = append(reopened, turn.TurnID)
		}
	}
	if !slices.Equal(reopened, []string{stopped}) {
		t.Errorf("reopened turns = %v, want %s once", reopened, stopped)
	}
}

// A turn a full disk stopped before its answer goes on once every file takes
// writes, whichever recovers first, and the message behind it runs next.
func TestAStoppedTurnGoesOnWhicheverFileRecoversFirst(t *testing.T) {
	for name, healFirst := range map[string]func(transcriptFull, storeFull *atomic.Bool){
		"both files recover at once":    nil,
		"the transcript recovers first": func(transcriptFull, _ *atomic.Bool) { transcriptFull.Store(false) },
		"the store recovers first":      func(_, storeFull *atomic.Bool) { storeFull.Store(false) },
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			transcriptFull, storeFull := stopOnAFullDisk(t, s, adapter)
			calls := 0
			for range 3 {
				adapter.Script(func(context.Context) (llm.Response, error) {
					calls++
					return agenttest.CommunicateResponse(true, "answered"), nil
				})
			}
			if healFirst != nil {
				healFirst(transcriptFull, storeFull)
				clk.Advance(backoff.MaxDelay)
				clk.Drain()
				if err := runAcceptedInput(s); err == nil || calls != 0 {
					t.Fatalf("input before both files recovered = %v after %d model calls, want a refusal before any", err, calls)
				}
			}
			wakes.sent.Store(0)
			transcriptFull.Store(false)
			storeFull.Store(false)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if wakes.sent.Load() == 0 {
				t.Error("the disk takes writes again, but nothing woke the waiting message")
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("the stopped turn did not go on once the disk recovered: %v", err)
			}
			if calls != 1 {
				t.Errorf("%d model calls after the stop, want one, for the message that waited", calls)
			}
			requireNothingOwed(t, s)
			served.settle(t, s)
			requireStoppedTurnWentOn(t, s)
		})
	}
}

// A turn a full disk stopped before its answer goes on in the next process too,
// whichever of its files the closing session could still write.
func TestAStoppedTurnGoesOnAfterARestart(t *testing.T) {
	for name, tc := range map[string]struct{ storeRecovers, transcriptRecovers bool }{
		"both files recover before the close": {storeRecovers: true, transcriptRecovers: true},
		"only the transcript recovers":        {transcriptRecovers: true},
		"only the store recovers":             {storeRecovers: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newFailClosedSessionWithClock(t, nil, agenttest.NewFakeClock())
			served := serveFailClosedSession(s)
			transcriptFull, storeFull := stopOnAFullDisk(t, s, adapter)
			transcriptFull.Store(!tc.transcriptRecovers)
			storeFull.Store(!tc.storeRecovers)
			served.settle(t, s)

			calls := 0
			restarted := &agenttest.ExecutionAdapter{}
			for range 3 {
				restarted.Script(func(context.Context) (llm.Response, error) {
					calls++
					return agenttest.CommunicateResponse(true, "answered"), nil
				})
			}
			restored := restoreExecutionSessionWith(t, s.stateDir, s.ID(), restarted)
			if err := runAcceptedInput(restored); err != nil {
				t.Fatal(err)
			}
			if calls != 2 {
				t.Errorf("%d model calls after the restart, want one for each message", calls)
			}
			requireStoppedTurnWentOn(t, restored)
		})
	}
}

// A closing session saves the settlement its disk refused.
func TestClosingSavesTheSettlementTheDiskRefused(t *testing.T) {
	s, adapter := newFailClosedSessionWithClock(t, nil, agenttest.NewFakeClock())
	served := serveFailClosedSession(s)
	var full atomic.Bool
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	store, err := mutationstore.New(fullDiskFs{Fs: afero.NewOsFs(), full: &full}, s.stateDir, s.id, mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	adapter.Script(func(context.Context) (llm.Response, error) {
		full.Store(true)
		return agenttest.CommunicateResponse(true, "the answer"), nil
	})
	acceptStart(t, s, "answered")
	_ = runAcceptedInput(s)
	if len(messagesOnDisk(t, s).PendingExecutions) == 0 {
		t.Fatal("setup: the full disk took the settlement")
	}
	full.Store(false)
	served.settle(t, s)
	if pending := messagesOnDisk(t, s).PendingExecutions; len(pending) != 0 {
		t.Errorf("work left in the store after the close: %+v", pending)
	}
}

// Whatever stopped a served session, it admits input again once its transcript
// takes entries: the stopped turn gets its one completion, a later input runs,
// and history holds every message a client was shown.
func TestAStoppedSessionResumesAfterEveryTranscriptFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		breakTranscript func(*testing.T, *Session, *atomic.Bool)
		endTurn         bool
	}{
		"torn entry": {
			breakTranscript: func(t *testing.T, s *Session, _ *atomic.Bool) { tearToolResults(t, s) },
		},
		"unrecorded message": {
			breakTranscript: func(t *testing.T, s *Session, healed *atomic.Bool) {
				refuseEntriesUntil(t, s, schema.TurnCommunicate, healed)
			},
			endTurn: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			var healed atomic.Bool
			tc.breakTranscript(t, s, &healed)
			adapter.Script(func(context.Context) (llm.Response, error) {
				return agenttest.CommunicateResponse(tc.endTurn, "before the stop"), nil
			})
			if _, err := s.ProcessInput(context.Background(), "stopped", nil); err == nil {
				t.Fatal("setup: the input completed on a transcript that lost an entry")
			}
			if _, err := s.ProcessInput(context.Background(), "refused", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
				t.Fatalf("setup: input on the stopped session = %v, want the fail-closed refusal", err)
			}
			healed.Store(true)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if _, err := s.ProcessInput(context.Background(), "again", nil); err != nil {
				t.Fatalf("input after the transcript recovered = %v", err)
			}
			evs := served.settle(t, s)
			turns := transcriptTurnsOf(t, s)
			order, spans := sessiontest.EntriesByTurn(turns)
			var statuses []schema.TurnCompletionStatus
			for _, turnID := range order {
				if spans[turnID][0].TurnKind == schema.TurnSpanExecution {
					statuses = append(statuses, completionsOf(turns, turnID)...)
				}
			}
			if len(statuses) != 2 || statuses[0] == schema.TurnCompleted || statuses[1] != schema.TurnCompleted {
				t.Fatalf("completions = %v, want the stopped turn ended uncompleted and the later one completed", statuses)
			}
			recorded := map[string]bool{}
			for _, turn := range turns {
				if turn.Kind == schema.TurnCommunicate {
					recorded[turn.Communicate.Message] = true
				}
			}
			for _, ev := range evs {
				if shown, ok := ev.Data.(events.CommunicateData); ok && !recorded[shown.Message] {
					t.Fatalf("history misses a message a client was shown: %q", shown.Message)
				}
			}
		})
	}
}

// unsyncableFs is the real filesystem on a disk that, while broken is set,
// takes bytes but neither syncs them nor takes them back.
type unsyncableFs struct {
	afero.Fs
	broken *atomic.Bool
}

func (fs unsyncableFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return unsyncableFile{File: f, broken: fs.broken}, nil
}

type unsyncableFile struct {
	afero.File
	broken *atomic.Bool
}

func (f unsyncableFile) Sync() error {
	if f.broken.Load() {
		return syscall.EIO
	}
	return f.File.Sync()
}

func (f unsyncableFile) Truncate(size int64) error {
	if f.broken.Load() {
		return syscall.EIO
	}
	return f.File.Truncate(size)
}

// A goal the stop kept from its next continuation gets it once the session
// runs again: the completed turn before it left the goal active, however many
// tries its completion took to reach the disk.
func TestAStoppedSessionContinuesItsGoal(t *testing.T) {
	for name, unsyncedFirst := range map[string]bool{
		"the first retry records the completion":     false,
		"the first retry cannot sync the completion": true,
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			var kicks atomic.Int32
			s.SetKickFunc(func(string) { kicks.Add(1) })
			var healed, unsyncable atomic.Bool
			useTranscriptDisk(t, s, entryRefusingFs{Fs: unsyncableFs{Fs: afero.NewOsFs(), broken: &unsyncable}, kind: schema.TurnCompletion, healed: &healed})
			adapter.Script(func(ctx context.Context) (llm.Response, error) {
				if _, err := s.SetGoal(ctx, "finish the task"); err != nil {
					t.Error(err)
				}
				return agenttest.CommunicateResponse(true, "started"), nil
			})
			_, _ = s.ProcessInput(context.Background(), "work", nil)
			healed.Store(true)
			if unsyncedFirst {
				unsyncable.Store(true)
				clk.Advance(backoff.MaxDelay)
				clk.Drain()
				unsyncable.Store(false)
			}
			if got := kicks.Load(); got != 0 {
				t.Fatalf("a stopped session started %d goal continuations", got)
			}
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if got := kicks.Load(); got != 1 {
				t.Fatalf("%d goal continuations after the stop ended, want 1", got)
			}
			served.settle(t, s)
		})
	}
}

// A stopped session that closes before its next retry still records the
// completion it owes, if the disk takes it: the turn ended completed, and a
// restart must not find it open and call it interrupted.
func TestClosingAStoppedSessionRecordsTheCompletionItOwes(t *testing.T) {
	s, _ := newFailClosedSessionWithClock(t, nil, agenttest.NewFakeClock())
	served := serveFailClosedSession(s)
	var healed atomic.Bool
	refuseEntriesUntil(t, s, schema.TurnCompletion, &healed)
	_, _ = s.ProcessInput(context.Background(), "finish", nil)
	healed.Store(true)
	served.settle(t, s)
	_, spans := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	for turnID, span := range spans {
		if span[0].TurnKind != schema.TurnSpanExecution {
			continue
		}
		if got := completionsOf(span, turnID); len(got) != 1 || got[0] != schema.TurnCompleted {
			t.Fatalf("completions of the stopped turn = %v, want it completed once", got)
		}
	}
}

// Any other entry whose append rolls back cleanly leaves the writer usable
// and the served session running: the caller's own error handling applies
// (an unrecorded USER_INPUT fails its input), and nothing fails closed. Only
// COMMUNICATE and completions, and a poisoned, missing or never-created
// writer, fail a served session closed.
func TestACleanRollbackOfAnOrdinaryEntryKeepsTheSessionRunning(t *testing.T) {
	s, _ := newFailClosedSession(t, nil)
	served := serveFailClosedSession(s)
	refuseEntries(t, s, schema.TurnUserInput)
	for _, input := range []string{"first", "second"} {
		_, err := s.ProcessInput(context.Background(), input, nil)
		if err == nil || errors.Is(err, ErrTranscriptFailedClosed) {
			t.Fatalf("input %q with its USER_INPUT rolled back = %v, want the append's own error", input, err)
		}
	}
	if s.attachedTranscript().Poisoned() {
		t.Fatal("a clean rollback poisoned the writer")
	}
	if got := failClosedDiagnostics(served.settle(t, s)); got != 0 {
		t.Fatalf("%d fail-closed diagnostics, want 0", got)
	}
}

// syncTrackingFs is the real filesystem whose files report, for each entry
// kind, whether a line of that kind was fsynced before the next write.
type syncTrackingFs struct {
	afero.Fs
	mu     *sync.Mutex
	last   *string
	synced map[string]bool
}

func (fs syncTrackingFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return syncTrackingFile{File: f, fs: fs}, nil
}

type syncTrackingFile struct {
	afero.File
	fs syncTrackingFs
}

func (f syncTrackingFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	*f.fs.last = ""
	for _, kind := range []schema.TurnKind{schema.TurnCommunicate, schema.TurnCompletion} {
		if bytes.Contains(p, []byte(`"kind":"`+string(kind)+`"`)) {
			*f.fs.last = string(kind)
		}
	}
	f.fs.mu.Unlock()
	return f.File.Write(p)
}

func (f syncTrackingFile) Sync() error {
	f.fs.mu.Lock()
	if *f.fs.last != "" {
		f.fs.synced[*f.fs.last] = true
	}
	f.fs.mu.Unlock()
	return f.File.Sync()
}

// COMMUNICATE and completion entries go through the synced door: each is
// fsynced as it is recorded, so a delivered message or a terminal status
// survives a crash. The writer's buffered door is held to an hour here, so
// only a synced write fsyncs.
func TestCommunicateAndCompletionEntriesAreSynced(t *testing.T) {
	s, adapter := newFailClosedSession(t, nil)
	served := serveFailClosedSession(s)
	tracking := syncTrackingFs{Fs: afero.NewOsFs(), mu: &sync.Mutex{}, last: new(string), synced: map[string]bool{}}
	w, _, err := transcript.OpenWriterForSessionWithFS(tracking, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	w.SyncInterval = time.Hour
	s.mu.Lock()
	previous := s.transcript
	s.transcript = w
	s.mu.Unlock()
	t.Cleanup(func() { _ = previous.Close() })
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "synced"), nil
	})
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	served.settle(t, s)
	tracking.mu.Lock()
	defer tracking.mu.Unlock()
	for _, kind := range []schema.TurnKind{schema.TurnCommunicate, schema.TurnCompletion} {
		if !tracking.synced[string(kind)] {
			t.Errorf("a %s entry was not fsynced as it was recorded", kind)
		}
	}
}

// retainedBarrierFs makes the next appended entry whose line contains marker
// a retained record: its own fsync fails and the rollback that would take it
// back out fails too, so the whole line stays in the file. Every
// EstablishDurability barrier call that follows -- the one recordSynced makes
// inline, and any later retry -- fails as long as remaining > 0, decrementing
// it each time; once remaining reaches 0 a barrier call succeeds.
type retainedBarrierFs struct {
	afero.Fs
	mu         sync.Mutex
	marker     []byte
	pending    bool // the marked line's own sync (and then rollback) still owed
	rollback   bool // the marked line's rollback still owed, after its sync failed
	armed      bool // the marked line is now retained; barrier calls start counting
	remaining  int
	barrierErr error
	succeeded  int // real (unfaulted) Sync() calls this fs let through, once armed
}

func (fs *retainedBarrierFs) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	return &retainedBarrierFile{File: f, fs: fs}, nil
}

type retainedBarrierFile struct {
	afero.File
	fs *retainedBarrierFs
}

func (file *retainedBarrierFile) Write(p []byte) (int, error) {
	file.fs.mu.Lock()
	if bytes.Contains(p, file.fs.marker) {
		file.fs.pending = true
	}
	file.fs.mu.Unlock()
	return file.File.Write(p)
}

func (file *retainedBarrierFile) Sync() error {
	file.fs.mu.Lock()
	if file.fs.pending {
		file.fs.pending = false
		file.fs.rollback = true
		file.fs.mu.Unlock()
		return errors.New("injected marked-entry sync failure")
	}
	if file.fs.armed && file.fs.remaining > 0 {
		file.fs.remaining--
		err := file.fs.barrierErr
		file.fs.mu.Unlock()
		return err
	}
	file.fs.mu.Unlock()
	err := file.File.Sync()
	if err == nil {
		file.fs.mu.Lock()
		file.fs.succeeded++
		file.fs.mu.Unlock()
	}
	return err
}

func (file *retainedBarrierFile) Truncate(size int64) error {
	file.fs.mu.Lock()
	if file.fs.rollback {
		file.fs.rollback = false
		file.fs.armed = true
		file.fs.mu.Unlock()
		return errors.New("injected marked-entry rollback failure")
	}
	file.fs.mu.Unlock()
	return file.File.Truncate(size)
}

// attachRetainedBarrierWrite swaps s's writer for one whose next write of an
// entry of kind is retained (its own sync and rollback fail), then fails
// EstablishDurability barrierFailures times before a barrier call succeeds.
func attachRetainedBarrierWrite(t *testing.T, s *Session, kind schema.TurnKind, barrierFailures int) *retainedBarrierFs {
	t.Helper()
	fs := &retainedBarrierFs{Fs: afero.NewOsFs(), marker: []byte(`"kind":"` + string(kind) + `"`), remaining: barrierFailures, barrierErr: errors.New("injected barrier failure")}
	w, _, err := transcript.OpenWriterForSessionWithFS(fs, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	w.SyncInterval = time.Hour
	s.mu.Lock()
	previous := s.transcript
	s.transcript = w
	s.mu.Unlock()
	t.Cleanup(func() { _ = previous.Close() })
	return fs
}

// driveDurabilityRetries advances clk once per pending retry attempt, up to
// attempts times, waiting for the retry goroutine to park on the clock before
// each advance -- deterministic, no wall-clock sleep. baseline is the number
// of unrelated waiters already parked on clk (a session's own background
// timers, such as its worktree-lane sweep) before the retry goroutine adds
// its own, so BlockUntil waits for baseline+1 rather than being satisfied by
// those unrelated waiters alone.
func driveDurabilityRetries(clk *agenttest.FakeClock, baseline, attempts int) {
	for range attempts {
		clk.BlockUntil(baseline + 1)
		clk.Advance(durabilityRetryMaxDelay)
	}
}

// A completion (or COMMUNICATE) entry whose fsync and rollback both fail is
// retained: adopted and announced immediately. When the durability barrier
// fails a few times and then succeeds, the background retry settles the debt
// without ever failing the served session closed, and the entry appears
// exactly once in history.
func TestRetainedCompletionSettlesAfterRetryingTheBarrier(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	attachRetainedBarrierWrite(t, s, schema.TurnCompletion, 2)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "settles"), nil
	})
	baseline := clk.BlockedCount()
	if _, err := s.ProcessInput(context.Background(), "finish", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	driveDurabilityRetries(clk, baseline, 2)
	s.sendersWG.Wait() // the retry goroutine settles or exhausts before this returns
	if _, err := s.ProcessInput(context.Background(), "again", nil); err != nil {
		t.Fatalf("input after the completion settled = %v, want no fail-closed refusal", err)
	}
	evs := served.settle(t, s)
	if got := failClosedDiagnostics(evs); got != 0 {
		t.Fatalf("%d fail-closed diagnostics, want 0: the barrier eventually settled", got)
	}
	// TURN_COMPLETION entries are transcript-only and never enter in-memory
	// history (sessionHistory), so read the raw file to confirm the retained
	// entry was adopted, not re-appended, once the barrier settled: one
	// completion per ProcessInput call (two turns ran here), each at its own
	// ordinal.
	var ordinals []int
	completions := 0
	for _, entry := range decodeTranscriptEntries(t, afero.NewOsFs(), s.TranscriptPath()) {
		if entry.Turn.Kind == schema.TurnCompletion {
			completions++
			ordinals = append(ordinals, entry.Seq)
		}
	}
	if completions != 2 {
		t.Fatalf("%d completion entries on disk, want 2 (one per turn)", completions)
	}
	if ordinals[0] == ordinals[1] {
		t.Fatalf("both completion entries at seq %d: the retained one was re-appended", ordinals[0])
	}
}

// When the durability barrier never succeeds, the retry budget exhausts and a
// served session fails closed: a completion's terminal status must never be
// left undurable forever.
func TestRetainedCompletionFailsAServedSessionClosedAfterExhaustingRetries(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	attachRetainedBarrierWrite(t, s, schema.TurnCompletion, durabilityRetryAttempts+1)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "never settles"), nil
	})
	baseline := clk.BlockedCount()
	if _, err := s.ProcessInput(context.Background(), "finish", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	driveDurabilityRetries(clk, baseline, durabilityRetryAttempts)
	s.sendersWG.Wait() // the retry goroutine fails closed (or not) before this returns
	if _, err := s.ProcessInput(context.Background(), "again", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("input after exhausted retries = %v, want the fail-closed refusal", err)
	}
	if got := failClosedDiagnostics(served.settle(t, s)); got != 1 {
		t.Fatalf("%d fail-closed diagnostics, want 1", got)
	}
}

// An unserved session keeps warn-and-continue even when the durability
// barrier never succeeds: the retry runs, exhausts, and the session keeps
// running -- only a served session's fail-closed rule applies. Marked at the
// completion entry (not COMMUNICATE): once durability is never established,
// w.lastSync never advances, so every later synced write in the SAME turn
// (the completion that follows a COMMUNICATE) would also retry its own
// barrier, tangling this test's attempt count with a second retry goroutine;
// the completion is the turn's last synced write, so marking it keeps this
// test to the one retry loop the assertions below drive.
func TestRetainedCompletionOnAnUnservedSessionKeepsRunningAfterExhaustingRetries(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	evs := drainEvents(s)
	attachRetainedBarrierWrite(t, s, schema.TurnCompletion, durabilityRetryAttempts+1)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "delivered anyway"), nil
	})
	baseline := clk.BlockedCount()
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	driveDurabilityRetries(clk, baseline, durabilityRetryAttempts)
	s.sendersWG.Wait() // the retry goroutine exhausts (or not) before this returns
	if _, err := s.ProcessInput(context.Background(), "again", nil); err != nil {
		t.Fatalf("input on an unserved session after exhausted retries = %v, want it to keep running", err)
	}
	s.Close()
	got := evs()
	if countKind(got, events.EventCommunicate) < 1 {
		t.Fatal("an unserved session's communicate was not announced")
	}
	if failClosedDiagnostics(got) != 0 {
		t.Fatal("an unserved session failed closed after exhausting durability retries")
	}
}

// The retry loop must re-fetch the attached writer every attempt, not
// capture it once: attention recovery legitimately reopens the transcript on
// a NEW *transcript.Writer for the same file mid-retry and closes the old
// handle (agent/session_attention.go's foldDelegateAttentionDurability). A
// stale captured handle would read Closed() true on a session that never
// shut down and silently abandon the retry, losing the durability debt with
// no warning and no fail-closed. A barrier call on the reopened handle still
// settles the earlier bytes: fsync flushes the whole file, not only what
// that specific handle itself wrote.
func TestRetainedCompletionSettlesAfterTheWriterIsReopenedMidRetry(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	// The original writer never settles on its own.
	attachRetainedBarrierWrite(t, s, schema.TurnCompletion, durabilityRetryAttempts+1)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return agenttest.CommunicateResponse(true, "settles after reopen"), nil
	})
	baseline := clk.BlockedCount()
	if _, err := s.ProcessInput(context.Background(), "finish", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	// Wake the retry goroutine's first sleep; it fails against the original
	// writer and re-arms its second sleep. Wait for it to actually park there
	// (not just for Advance to return) before touching the writer at all: an
	// Advance only delivers to the goroutine's channel and returns, it does
	// not wait for the goroutine to resume and finish its post-wake work, so
	// swapping the writer right after Advance would race the goroutine's own
	// re-fetch of it.
	clk.BlockUntil(baseline + 1)
	clk.Advance(durabilityRetryMaxDelay)
	clk.BlockUntil(baseline + 1)
	// Now it is safely parked in Sleep, not mid-flight: simulate attention
	// recovery, which swaps in a writer that settles immediately and closes
	// the old one, exactly as setTranscriptLocked + writer.Close() does in
	// production.
	s.mu.Lock()
	oldWriter := s.transcript
	s.mu.Unlock()
	newFS := attachRetainedBarrierWrite(t, s, schema.TurnCompletion, 0)
	// The old writer is still dirty against a barrier that never succeeds, so
	// its own Close() also fails its flush; that failure is not what this
	// test is about (production's real fault would be a genuine disk error,
	// not this injected one) -- only that Close() marks it closed, which it
	// does before returning any error.
	_ = oldWriter.Close()
	if !oldWriter.Closed() {
		t.Fatal("setup: the old writer must be marked closed for this test to exercise the stale-handle bug")
	}
	// One more attempt is all a fixed retry loop needs: it re-fetches the
	// writer, finds the reopened one, and its barrier succeeds immediately.
	clk.Advance(durabilityRetryMaxDelay)
	s.sendersWG.Wait()
	if refusal := s.failedClosedRefusal(); refusal != nil {
		t.Fatalf("failed closed after a legitimate writer reopen mid-retry: %v", refusal)
	}
	newFS.mu.Lock()
	succeeded := newFS.succeeded
	newFS.mu.Unlock()
	if succeeded == 0 {
		t.Fatal("the retry loop never reached the reopened writer's barrier; it abandoned the retry on the stale handle instead")
	}
	if got := failClosedDiagnostics(served.settle(t, s)); got != 0 {
		t.Fatalf("%d fail-closed diagnostics, want 0: the reopened writer settled durability", got)
	}
}

// A served session whose transcript could not be created at launch goes on once
// the disk takes the file, without a restart: it creates the transcript with
// what it recorded meanwhile, and runs the messages it accepted.
func TestAServedSessionCreatesItsTranscriptOnceTheDiskTakesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		refused, retries int
		diagnostics      int
	}{
		"before the first message": {},
		"behind a message":         {refused: 1, diagnostics: 1},
		"after a long outage":      {refused: 1, retries: 5, diagnostics: 1},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			var healed atomic.Bool
			s, adapter := newFailClosedSessionWithClock(t, func(point string) error {
				if point == "new_transcript" && !healed.Load() {
					return syscall.ENOSPC
				}
				return nil
			}, clk)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			calls := 0
			for range 3 {
				adapter.Script(func(context.Context) (llm.Response, error) {
					calls++
					return agenttest.CommunicateResponse(true, "the answer"), nil
				})
			}
			noted := schema.NewTurn(schema.TurnSteering, llm.User("noted before the transcript"))
			s.recordTurn(noted, noted)
			acceptStart(t, s, "first")
			for range tc.refused {
				if err := runAcceptedInput(s); !errors.Is(err, ErrTranscriptFailedClosed) {
					t.Fatalf("input without a transcript = %v, want the fail-closed refusal", err)
				}
			}
			for range tc.retries {
				clk.Advance(backoff.MaxDelay)
				clk.Drain()
			}
			healed.Store(true)
			wakes.sent.Store(0)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if tc.refused > 0 && wakes.sent.Load() == 0 {
				t.Error("the disk takes the transcript, but nothing woke the message")
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("the message did not run: %v", err)
			}
			if calls != 1 {
				t.Errorf("%d model calls, want 1", calls)
			}
			requireNothingOwed(t, s)
			if got := failClosedDiagnostics(served.settle(t, s)); got != tc.diagnostics {
				t.Errorf("%d fail-closed diagnostics, want %d", got, tc.diagnostics)
			}

			turns := transcriptTurnsOf(t, s)
			var before, users int
			for _, turn := range turns {
				switch {
				case turn.Kind == schema.TurnUserInput:
					users++
				case turn.Kind == schema.TurnSteering && users == 0 && turn.Message.Text() == noted.Message.Text():
					before++
				}
			}
			if before != 1 || users != 1 {
				t.Errorf("the transcript holds the earlier entry %d times and the message %d times, want each once and in order", before, users)
			}
			messageTurns(t, s, "first")
			restored := restoreExecutionSession(t, s.stateDir, s.ID())
			if len(sessionHistory(restored)) == 0 {
				t.Error("a restart reads no history")
			}
		})
	}
}

// guardedFs is the real filesystem on a disk whose writes and syncs may be
// refused.
type guardedFs struct {
	afero.Fs
	write, sync func() error
}

func (fs guardedFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return guardedFile{File: f, disk: fs}, nil
}

type guardedFile struct {
	afero.File
	disk guardedFs
}

func (f guardedFile) Write(p []byte) (int, error) {
	if f.disk.write != nil {
		if err := f.disk.write(); err != nil {
			return 0, err
		}
	}
	return f.File.Write(p)
}

func (f guardedFile) Sync() error {
	if f.disk.sync != nil {
		if err := f.disk.sync(); err != nil {
			return err
		}
	}
	return f.File.Sync()
}

// serveAcceptedInput runs accepted input as the daemon's serve loop does: it
// looks for more after every message it processed, whatever became of it. It
// returns how many it processed, at most limit.
func serveAcceptedInput(s *Session, limit int) int {
	for n := range limit {
		_, ran, _ := s.ProcessClientMutationStart(context.Background(), nil)
		if !ran {
			_, ran, _ = s.ProcessPendingUserInput(context.Background(), nil)
		}
		if !ran {
			return n
		}
	}
	return limit
}

// messageTurns is the execution turn each of ids ran as, by its place in the
// transcript, and fails the test unless each ran once and completed.
func messageTurns(t *testing.T, s *Session, ids ...string) (order []string) {
	t.Helper()
	turns := transcriptTurnsOf(t, s)
	for _, entry := range turns {
		if entry.Kind != schema.TurnUserInput || !slices.Contains(ids, entry.ClientMutationID) {
			continue
		}
		order = append(order, entry.ClientMutationID)
		if ends := completionsOf(turns, entry.TurnID); !slices.Equal(ends, []schema.TurnCompletionStatus{schema.TurnCompleted}) {
			t.Errorf("%s ended with completions %v, want one completed", entry.ClientMutationID, ends)
		}
	}
	return order
}

// requireNothingOwed checks that no message waits or runs in the
// client-mutation state on disk.
func requireNothingOwed(t *testing.T, s *Session) {
	t.Helper()
	if disk := messagesOnDisk(t, s); len(disk.PendingExecutions) != 0 || len(disk.InputQueue) != 0 || disk.ActiveTurnID != "" {
		t.Errorf("the store holds pending %v, queue %v, active turn %q, want nothing owed", disk.PendingExecutions, disk.InputQueue, disk.ActiveTurnID)
	}
}

// A message the transcript refuses stays accepted and visible. The daemon tries
// it again a bounded number of times while the disk is bad, and runs it once,
// ahead of the message behind it, when the disk works again.
func TestInputTheTranscriptRefusesWaitsForTheDisk(t *testing.T) {
	for name, tc := range map[string]struct {
		accept  func(*testing.T, *Session, string)
		visible func(*Session) bool
	}{
		"queued message": {accept: acceptQueued, visible: func(s *Session) bool { return s.queueDepth() == 2 }},
		"started turn": {accept: acceptStart, visible: func(s *Session) bool {
			pending, ok := projectedClientMutation(s, "first")
			return ok && pending.ExecutionState == "accepted" && s.queueDepth() == 1
		}},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			var bad atomic.Bool
			useTranscriptDisk(t, s, guardedFs{Fs: afero.NewOsFs(), sync: func() error {
				if bad.Load() {
					return syscall.EIO
				}
				return nil
			}})
			calls := 0
			for range 3 {
				adapter.Script(func(context.Context) (llm.Response, error) {
					calls++
					return agenttest.CommunicateResponse(true, "answered"), nil
				})
			}
			tc.accept(t, s, "first")
			acceptQueued(t, s, "second")

			bad.Store(true)
			const limit = 100
			tries := serveAcceptedInput(s, limit)
			const outage = 3 * time.Second
			for range outage / backoff.InitialDelay {
				if !tc.visible(s) {
					t.Fatal("the refused message is not shown as waiting")
				}
				clk.Advance(backoff.InitialDelay)
				clk.Drain()
				tries += serveAcceptedInput(s, limit)
			}
			if most := int(outage / backoff.InitialDelay); tries > most {
				t.Errorf("%d tries in %v, want at most %d", tries, outage, most)
			}
			if calls != 0 {
				t.Errorf("%d model calls for a message the transcript does not hold", calls)
			}

			bad.Store(false)
			wakes.sent.Store(0)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if wakes.sent.Load() == 0 {
				t.Error("nothing woke the waiting message")
			}
			serveAcceptedInput(s, limit)
			if calls != 2 {
				t.Errorf("%d model calls once the disk worked, want one for each message", calls)
			}
			served.settle(t, s)
			if order := messageTurns(t, s, "first", "second"); !slices.Equal(order, []string{"first", "second"}) {
				t.Errorf("messages ran in the order %v, want first and second once each", order)
			}
			requireNothingOwed(t, s)
		})
	}
}

// A message the client-mutation store cannot claim, take back or mark as
// recorded because its disk is full is not lost to the session either: it runs
// once, without a restart, once the disk takes writes.
func TestInputTheStoreCannotSaveRunsOnce(t *testing.T) {
	for name, accept := range map[string]func(*testing.T, *Session, string){"queued message": acceptQueued, "started turn": acceptStart} {
		// fill is called before each write of the transcript, with the store's
		// disk still writable, and says whether the transcript refuses it too.
		for refused, fill := range map[string]func(storeFull *atomic.Bool) (transcriptRefuses bool){
			"the claim": nil,
			"the claim's return": func(storeFull *atomic.Bool) bool {
				storeFull.Store(true)
				return true
			},
			"the mark of its entry": func(storeFull *atomic.Bool) bool {
				storeFull.Store(true)
				return false
			},
		} {
			t.Run(name+"/"+refused, func(t *testing.T) {
				clk := agenttest.NewFakeClock()
				s, adapter := newFailClosedSessionWithClock(t, nil, clk)
				served := serveFailClosedSession(s)
				wakes := countWakes(s)
				if err := s.ensureClientMutationStore(); err != nil {
					t.Fatal(err)
				}
				var storeFull, healed atomic.Bool
				store, err := mutationstore.New(fullDiskFs{Fs: afero.NewOsFs(), full: &storeFull}, s.stateDir, s.id, mutationstore.Faults{})
				if err != nil {
					t.Fatal(err)
				}
				s.clientMutations = store
				useTranscriptDisk(t, s, guardedFs{Fs: afero.NewOsFs(), write: func() error {
					if fill != nil && !healed.Load() && fill(&storeFull) {
						return syscall.ENOSPC
					}
					return nil
				}})
				calls := 0
				for range 3 {
					adapter.Script(func(context.Context) (llm.Response, error) {
						calls++
						return agenttest.CommunicateResponse(true, "answered"), nil
					})
				}
				accept(t, s, "message")
				if fill == nil {
					storeFull.Store(true)
				}
				const limit = 100
				if tries := serveAcceptedInput(s, limit); tries == limit {
					t.Error("the session tries a full disk without pause")
				}
				if !storeFull.Load() {
					t.Fatal("setup: the store's disk never filled up")
				}

				healed.Store(true)
				storeFull.Store(false)
				wakes.sent.Store(0)
				clk.Advance(backoff.MaxDelay)
				clk.Drain()
				if calls == 0 && wakes.sent.Load() == 0 {
					t.Error("nothing woke the waiting message")
				}
				serveAcceptedInput(s, limit)
				if calls != 1 {
					t.Errorf("%d model calls, want the message's one", calls)
				}
				served.settle(t, s)
				if ran := messageTurns(t, s, "message"); !slices.Equal(ran, []string{"message"}) {
					t.Errorf("messages that ran = %v, want the one once", ran)
				}
				requireNothingOwed(t, s)
			})
		}
	}
}

// A claim that finds nothing to run leaves nothing waiting for the disk, so the
// refusal of its save arms no retry.
func TestAClaimOfNothingDoesNotWaitForTheDisk(t *testing.T) {
	for name, claim := range map[string]func(*Session){
		"queued message": func(s *Session) { s.popQueueHead() },
		"started turn":   func(s *Session) { _, _, _ = s.claimClientMutationStart() },
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, _ := newFailClosedSessionWithClock(t, nil, clk)
			if err := s.ensureClientMutationStore(); err != nil {
				t.Fatal(err)
			}
			var full atomic.Bool
			full.Store(true)
			store, err := mutationstore.New(fullDiskFs{Fs: afero.NewOsFs(), full: &full}, s.stateDir, s.id, mutationstore.Faults{})
			if err != nil {
				t.Fatal(err)
			}
			s.clientMutations = store

			before := clk.BlockedCount()
			claim(s)
			if armed := clk.BlockedCount() - before; armed != 0 {
				t.Errorf("%d retries armed for a claim of nothing, want none", armed)
			}
		})
	}
}

// A retry held up by a slow disk runs alone. What the disk refuses meanwhile is
// tried again after it, although that retry itself leaves nothing owed.
func TestARetryOfASlowDiskRunsAlone(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	var storeFull, slow atomic.Bool
	store, err := mutationstore.New(fullDiskFs{Fs: afero.NewOsFs(), full: &storeFull}, s.stateDir, s.id, mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	syncing, synced := make(chan struct{}), make(chan struct{})
	endSync := sync.OnceFunc(func() { close(synced) })
	defer endSync()
	useTranscriptDisk(t, s, guardedFs{Fs: afero.NewOsFs(), sync: func() error {
		if slow.CompareAndSwap(true, false) {
			close(syncing)
			<-synced
		}
		return nil
	}})
	calls := 0
	for range 2 {
		adapter.Script(func(context.Context) (llm.Response, error) {
			calls++
			return agenttest.CommunicateResponse(true, "answered"), nil
		})
	}
	acceptStart(t, s, "message")
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("setup: claim = %v, %v", ok, err)
	}

	slow.Store(true)
	_ = s.failClosed(syscall.EIO)
	clk.Advance(backoff.InitialDelay)
	<-syncing
	armed := clk.PendingCallbacks()
	storeFull.Store(true)
	if err := s.returnUnrunStartClaim(claimed); !errors.Is(err, mutationstore.ErrUnsaved) {
		t.Fatalf("setup: the full disk took the returned claim: %v", err)
	}
	storeFull.Store(false)
	if beside := clk.PendingCallbacks() - armed; beside != 0 {
		t.Fatalf("%d more retries armed while one runs, want none", beside)
	}
	clk.Advance(backoff.MaxDelay)
	endSync()
	clk.Drain()
	if refusal := s.failedClosedRefusal(); refusal != nil {
		t.Errorf("the disk took everything, but the session stays stopped: %v", refusal)
	}

	clk.Advance(backoff.MaxDelay)
	clk.Drain()
	if state := messagesOnDisk(t, s).PendingExecutions["message"].ExecutionState; state != "accepted" {
		t.Errorf("the message is %q on disk, want the claim returned by the next retry", state)
	}
	serveAcceptedInput(s, 100)
	if calls != 1 {
		t.Errorf("%d model calls, want the message's one", calls)
	}
	served.settle(t, s)
	if ran := messageTurns(t, s, "message"); !slices.Equal(ran, []string{"message"}) {
		t.Errorf("messages that ran = %v, want the one once", ran)
	}
	requireNothingOwed(t, s)
}

// The serve loop claims a waiting message on the wake of a retry that has not
// returned yet. Refused again, the message waits for the next retry; taken, it
// runs.
func TestAMessageIsTriedOnceOnTheWakeOfARetry(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	var bad atomic.Bool
	useTranscriptDisk(t, s, guardedFs{Fs: afero.NewOsFs(), sync: func() error {
		if bad.Load() {
			return syscall.EIO
		}
		return nil
	}})
	calls := 0
	for range 2 {
		adapter.Script(func(context.Context) (llm.Response, error) {
			calls++
			return agenttest.CommunicateResponse(true, "answered"), nil
		})
	}
	const limit = 100
	serves, tries := false, 0
	s.SetClientMutationStartWakeFunc(func() {
		if serves {
			serves = false
			tries = serveAcceptedInput(s, limit)
		}
	})
	acceptStart(t, s, "message")
	bad.Store(true)
	serveAcceptedInput(s, limit)
	for _, refuses := range []bool{true, true, false} {
		bad.Store(refuses)
		serves, tries = true, 0
		clk.Advance(backoff.MaxDelay)
		clk.Drain()
		if tries != 1 {
			t.Fatalf("%d tries on the wake of a retry (disk refuses: %v), want one", tries, refuses)
		}
	}
	if calls != 1 {
		t.Errorf("%d model calls, want the message's one", calls)
	}
	served.settle(t, s)
	if ran := messageTurns(t, s, "message"); !slices.Equal(ran, []string{"message"}) {
		t.Errorf("messages that ran = %v, want the one once", ran)
	}
	requireNothingOwed(t, s)
}

// pinTestSnapshotConfigHome records the config home this test binary inherits,
// so snapshotConfigHomeForkError can tell a test's own per-test override from the
// process-wide isolation the binary established. TestMain calls it once, after it
// has pointed HOME and XDG_CONFIG_HOME at a directory that outlives the tests and
// before m.Run.
func pinTestSnapshotConfigHome() {
	dir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	testSnapshotConfigHome = dir
}

func TestMainPreservesCallerConfigWhenHomeCreationFails(t *testing.T) {
	testperm.RequireUnwritableDirEnforced(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	mode := filepath.Join(dir, "go", "telemetry", "mode")
	const sentinel = "local\n"
	testfs.WriteFile(t, mode, sentinel)

	// The child can inherit host-temp but cannot create a home beside it.
	t.Setenv(sandboxtest.RootVar, "")
	hostTemp, err := sandboxtest.RedirectHostTemp("evener-agent-home-denied-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(hostTemp.Root(), 0o700); err != nil {
			t.Error(err)
		}
		if err := hostTemp.Discard(); err != nil {
			t.Error(err)
		}
	})
	if err := os.Chmod(hostTemp.Root(), 0o555); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$", "-test.parallel=2")
	_, err = cmd.Output()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 2 {
		t.Fatalf("TestMain exit = %v, want setup failure", err)
	}
	if !bytes.Contains(exit.Stderr, []byte(hostTemp.Root())) {
		t.Errorf("TestMain did not identify the unwritable root: %s", exit.Stderr)
	}
	if got, err := os.ReadFile(mode); err != nil || string(got) != sentinel {
		t.Fatalf("caller telemetry mode = %q (err=%v), want %q", got, err, sentinel)
	}
	entries, err := os.ReadDir(filepath.Dir(mode))
	if err != nil || len(entries) != 1 {
		t.Fatalf("caller telemetry files = %v (err=%v), want only the original mode file", entries, err)
	}
}

// TestSnapshotConfigHomeForkRefusesAConfigHomeTheTestMoved is the runtime
// replacement for the source-scanning config-home audit (#1527, #6110): a test
// that moves the config home to its own temp dir and leaves the launch snapshot
// on is refused where the snapshot forks `go env`, whatever shape its options
// took. The test binary pins its own config home in TestMain, so a difference
// here is this test's own doing.
//
// It cannot run in parallel: it moves process-wide HOME and XDG_CONFIG_HOME with
// t.Setenv. Go's test driver runs every non-parallel top-level test to
// completion, Setenv's restore included, before any parallel test body runs, so
// omitting t.Parallel() is what keeps this safe rather than racy.
func TestSnapshotConfigHomeForkRefusesAConfigHomeTheTestMoved(t *testing.T) {
	moved := t.TempDir()
	t.Setenv("HOME", moved)
	t.Setenv("XDG_CONFIG_HOME", moved)

	if err := snapshotConfigHomeForkError(); err == nil {
		t.Fatal("the snapshot guard must refuse a config home this test moved")
	}

	_, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{testOnly: testConfig{minimalSystemPrompt: true, noSyncJobStore: true}})
	if err == nil {
		t.Fatal("NewSession must refuse the launch snapshot in a config home the test moved to its own temp dir")
	}
	if !errors.Is(err, errSnapshotConfigHomeFork) {
		t.Errorf("refusal = %v, want errSnapshotConfigHomeFork", err)
	}
}

// TestSnapshotConfigHomeForkAllowsAGatedFixtureWithAMovedHome proves the guard
// costs nothing to the tests the audit used to steer: a session built through
// newSession skips the launch snapshot, so a moved config home is never forked
// into and the construction succeeds.
func TestSnapshotConfigHomeForkAllowsAGatedFixtureWithAMovedHome(t *testing.T) {
	moved := t.TempDir()
	t.Setenv("HOME", moved)
	t.Setenv("XDG_CONFIG_HOME", moved)

	if sess := newSession(t); sess == nil {
		t.Fatal("newSession must build a session in a moved config home: its fixture skips the snapshot")
	}
}

// TestSnapshotConfigHomeForkAllowsThePinnedConfigHome proves the other side: the
// config home the test binary pinned outlives the tests, so a session that takes
// the snapshot in it still forks and still measures go.
func TestSnapshotConfigHomeForkAllowsThePinnedConfigHome(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withEnvironmentSnapshot())
	if !sess.capabilities.ToolsProbed || !sess.capabilities.OnPath["go"] {
		t.Fatalf("the snapshot in the pinned config home must still measure the toolchain: %+v", sess.capabilities)
	}
	mode, err := os.ReadFile(filepath.Join(testSnapshotConfigHome, "go", "telemetry", "mode"))
	if err != nil || string(mode) != "off\n" {
		t.Fatalf("pinned config home telemetry mode = %q (err=%v), want %q", string(mode), err, "off\n")
	}
	if _, err := os.Stat(filepath.Join(testSnapshotConfigHome, "go", "telemetry", "local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("telemetry local dir must not be created when telemetry is off, stat err = %v", err)
	}
}

// TestConfigHomeForkRefusal covers the decision itself: only a config home that
// differs from the pinned one is refused, and no pinned home means no opinion.
func TestConfigHomeForkRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		baseline string
		current  string
		refused  bool
	}{
		{name: "same home", baseline: "/home/u/.config", current: "/home/u/.config", refused: false},
		{name: "same home spelled differently", baseline: "/home/u/.config/", current: "/home/u/./.config", refused: false},
		{name: "no pinned home", baseline: "", current: "/tmp/TestX/001", refused: false},
		{name: "moved to a temp home", baseline: "/home/u/.config", current: "/tmp/TestX/001", refused: true},
		{name: "moved within the same parent", baseline: "/home/u/.config", current: "/home/u/other", refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := configHomeForkRefusal(tc.baseline, tc.current)
			if !tc.refused {
				if err != nil {
					t.Fatalf("configHomeForkRefusal(%q, %q) must allow: %v", tc.baseline, tc.current, err)
				}
				return
			}
			if !errors.Is(err, errSnapshotConfigHomeFork) {
				t.Fatalf("configHomeForkRefusal(%q, %q) = %v, want errSnapshotConfigHomeFork", tc.baseline, tc.current, err)
			}
		})
	}
	// A symlinked spelling of one directory is the same home; on a host whose
	// temp dir has no symlink this degrades to the exact-string case above.
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err == nil {
		if err := configHomeForkRefusal(dir, link); err != nil {
			t.Errorf("a symlinked spelling of the pinned home must be allowed: %v", err)
		}
	}
}

func TestInvalidRasterToolResultRemainsRecoverable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
		data []byte
	}{
		{name: "PNGWithMisleadingExtension", path: "frame.txt", data: pngWithExtraScanline(t)},
		{name: "TruncatedBMP", path: "frame.bmp", data: bmpWithoutPixels()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testInvalidRasterToolResultRemainsRecoverable(t, test.path, test.data)
		})
	}
}

func testInvalidRasterToolResultRemainsRecoverable(t *testing.T, name string, data []byte) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
		t.Fatalf("malformed raster fixture must have a valid header: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write malformed raster: %v", err)
	}

	var requestErr error
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "read_invalid_image",
			Name:      "read_file",
			Type:      "function",
			Arguments: json.RawMessage(fmt.Sprintf(`{"file_path":%q,"intent":"inspect it"}`, name)),
		})
	}, func(req llm.Request) llm.Response {
		result := findToolResult(req, "read_invalid_image")
		switch {
		case result == nil:
			requestErr = fmt.Errorf("next request has no tool result: %+v", req.Messages)
		case !result.IsError:
			requestErr = fmt.Errorf("invalid image tool result is not an error: %+v", result)
		case len(result.ImageData) != 0 || result.ImageMediaType != "":
			requestErr = fmt.Errorf("invalid image bytes reached the next request: %+v", result)
		case !strings.Contains(fmt.Sprint(result.Content), "invalid image data"):
			requestErr = fmt.Errorf("tool error does not explain the invalid image: %+v", result)
		}
		return agenttest.FinalResponse("recovered")
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{AgentName: "explorer"},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	drainEvents(sess)

	out, err := sess.ProcessInput(context.Background(), "inspect "+name, nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	if strings.TrimSpace(out) != "recovered" {
		t.Fatalf("output = %q, want recovered", out)
	}
}

func bmpWithoutPixels() []byte {
	data := make([]byte, 54)
	copy(data, "BM")
	binary.LittleEndian.PutUint32(data[2:6], 58)
	binary.LittleEndian.PutUint32(data[10:14], 54)
	binary.LittleEndian.PutUint32(data[14:18], 40)
	binary.LittleEndian.PutUint32(data[18:22], 1)
	binary.LittleEndian.PutUint32(data[22:26], 1)
	binary.LittleEndian.PutUint16(data[26:28], 1)
	binary.LittleEndian.PutUint16(data[28:30], 24)
	binary.LittleEndian.PutUint32(data[34:38], 4)
	return data
}

func pngWithExtraScanline(t *testing.T) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write([]byte{
		0, 0, 0, 0,
		0, 0, 0, 0,
	}); err != nil {
		t.Fatalf("compress malformed PNG pixels: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close malformed PNG compressor: %v", err)
	}

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], 1)
	binary.BigEndian.PutUint32(ihdr[4:8], 1)
	ihdr[8] = 8
	ihdr[9] = 2

	data := append([]byte{}, []byte("\x89PNG\r\n\x1a\n")...)
	data = appendPNGChunk(data, "IHDR", ihdr)
	data = appendPNGChunk(data, "IDAT", compressed.Bytes())
	return appendPNGChunk(data, "IEND", nil)
}

func appendPNGChunk(dst []byte, kind string, data []byte) []byte {
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(data)))
	dst = append(dst, length...)
	dst = append(dst, kind...)
	dst = append(dst, data...)
	checksum := crc32.ChecksumIEEE(append([]byte(kind), data...))
	binary.BigEndian.PutUint32(length, checksum)
	return append(dst, length...)
}

// copyCrashImage copies a running session's state directory as it stands. A
// file that is gone before it is read was a temporary one.
func copyCrashImage(t *testing.T, stateDir, image string) {
	t.Helper()
	if err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		rel, err := filepath.Rel(stateDir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(image, rel), 0o700)
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(image, rel), data, 0o600)
	}); err != nil {
		t.Errorf("copy the crash image: %v", err)
	}
}

// Every producer that manufactures machinery notification content for a
// persisted message must set the part's Machinery flag at construction:
// display-side filtering (apptranscript.UserFacingTextForTurn) matches the flag
// alone, so an unflagged machinery note would leak into reloaded bubbles —
// and an unflagged exact-block part is indistinguishable from a user pasting
// the same block verbatim. These tests pin each producer site.

// TestSteeringMessageToLLMFlagsNotificationText: notification-kind steering
// (e.g. the cancelled-callback-watches restart notice) is session machinery;
// human steering text is the user's own words and must stay unflagged.
func TestSteeringMessageToLLMFlagsNotificationText(t *testing.T) {
	t.Parallel()
	notice := steeringMessage{
		Text: callbackWatchesCancelledAtRestartMessage,
		Kind: events.SteeringKindNotification,
	}
	msg := (&Session{}).steeringMessageToLLM(notice)
	if len(msg.Content) != 1 || msg.Content[0].Kind != llm.ContentText {
		t.Fatalf("notification steering parts=%+v, want one text part", msg.Content)
	}
	if !msg.Content[0].Machinery {
		t.Fatalf("notification steering text must be flagged as machinery: %+v", msg.Content[0])
	}

	human := steeringMessage{Text: "look at this", Source: "user"}
	humanMsg := (&Session{}).steeringMessageToLLM(human)
	if len(humanMsg.Content) != 1 {
		t.Fatalf("human steering parts=%+v", humanMsg.Content)
	}
	if humanMsg.Content[0].Machinery {
		t.Fatal("human steering text must not be flagged as machinery")
	}
}

// TestSkillDeliveryMessageKeepsNoteAndBodyInOneFlaggedPart: the
// changed-on-disk carrier is one machinery-flagged part carrying the note
// and the body concatenated exactly as before, so the wire text stays
// byte-identical on every adapter — including chatcompletions'
// textFromParts, which joins separate text parts with an extra newline.
func TestSkillDeliveryMessageKeepsNoteAndBodyInOneFlaggedPart(t *testing.T) {
	t.Parallel()
	note := sysmsg.Notification(fmt.Sprintf("Skill %q changed on disk since its earlier activation; the complete current instructions follow.", "brioche"))
	body := "# Brioche skill\nButter the pan."
	msg := skillDeliveryMessage(note, body)
	if len(msg.Content) != 1 {
		t.Fatalf("parts=%+v, want the note and body in one part", msg.Content)
	}
	if msg.Content[0].Text != note+"\n\n"+body || !msg.Content[0].Machinery {
		t.Fatalf("carrier part=%+v, want the flagged concatenation note+\\n\\n+body", msg.Content[0])
	}
	if got, want := msg.Text(), note+"\n\n"+body; got != want {
		t.Fatalf("model-facing text changed: got %q, want %q", got, want)
	}

	plain := skillDeliveryMessage("", body)
	if len(plain.Content) != 1 || plain.Content[0].Text != body || plain.Content[0].Machinery {
		t.Fatalf("empty-note parts=%+v, want one ordinary unflagged body part", plain.Content)
	}
	if plain.Text() != body {
		t.Fatalf("empty-note text=%q, want the body verbatim", plain.Text())
	}
}

// TestRecordSkillReloadNotificationFlagsNotice: the reload explanations
// (failure, reuse, context-budget) are block-wrapped machinery; the
// recorded turn must flag its part.
func TestRecordSkillReloadNotificationFlagsNotice(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	notice := skillReloadReuseNotification("brioche")
	outcome := schema.SkillActivationOutcome{Status: "failed"}
	if err := s.recordSkillReloadNotification(notice, outcome, nil); err != nil {
		t.Fatalf("recordSkillReloadNotification: %v", err)
	}
	s.mu.Lock()
	last := s.history[len(s.history)-1]
	s.mu.Unlock()
	if len(last.Message.Content) != 1 || !last.Message.Content[0].Machinery {
		t.Fatalf("recorded reload notice part=%+v, want one flagged machinery part", last.Message.Content)
	}
	if last.Message.Text() != notice {
		t.Fatalf("recorded text=%q, want the notice verbatim", last.Message.Text())
	}
}

// A model call's error can carry a provider's body, which can echo the
// user's own request. The warnings built from those errors reach
// Notification hooks, so each stays bare (#3386): these drive every such
// warning through its real emit path with a body carrying a canary, and
// check the warning names what happened without the body.
const warningCanary = "user-private-prompt"

// canaryStrategy is a context strategy whose calls fail with the canary.
type canaryStrategy struct{}

func (canaryStrategy) Name() string                 { return "canary" }
func (canaryStrategy) Tools() []tool.RegisteredTool { return nil }
func (canaryStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return errors.New("summarizer said: " + warningCanary)
}
func (canaryStrategy) AfterAction(context.Context, []schema.Turn, *llm.Client) error {
	return errors.New("summarizer said: " + warningCanary)
}

func canarySession(t *testing.T, steps ...func(llm.Request) (llm.Response, error)) (*Session, *fakeErrAdapter) {
	t.Helper()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("canary-provider", steps)
	client.Register(adapter)
	sess, err := NewSession(client, testOpenAICompatProfile("canary-provider", "canary-model", 0), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess, adapter
}

// requireBareWarning finds the warning labelled label and checks it leaves
// the canary out.
func requireBareWarning(t *testing.T, captured []events.SessionEvent, label string) {
	t.Helper()
	found := false
	for _, warning := range warningEvents(captured) {
		if strings.Contains(warning.Message, warningCanary) {
			t.Fatalf("warning %q carries the error body", warning.Message)
		}
		found = found || strings.HasPrefix(warning.Message, label)
	}
	if !found {
		t.Fatalf("no %q warning in %+v", label, warningEvents(captured))
	}
}

func TestModelCallWarningsLeaveTheErrorBodyOut(t *testing.T) {
	t.Parallel()
	body := "blocked by the content filter: messages[1].content began " + warningCanary

	t.Run("content filter retry", func(t *testing.T) {
		t.Parallel()
		sess, _ := canarySession(t, func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("canary-provider", 400, "the response was "+body, nil, nil)
		})
		eventsDone := captureSessionEvents(sess)
		_, _ = sess.ProcessInput(context.Background(), "task", nil)
		sess.Close()
		requireBareWarning(t, <-eventsDone, "Content filter hit")
	})

	t.Run("context length", func(t *testing.T) {
		t.Parallel()
		contextErr := func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("canary-provider", 413, "context length exceeded: "+body, nil, nil)
		}
		sess, _ := canarySession(t, slices.Repeat([]func(llm.Request) (llm.Response, error){contextErr}, 2)...)
		eventsDone := captureSessionEvents(sess)
		sess.strategy = nil
		sess.contextMgr = nil
		_, _ = sess.ProcessInput(context.Background(), "task", nil)
		sess.Close()
		requireBareWarning(t, <-eventsDone, "Context length exceeded")
	})

	t.Run("context strategy", func(t *testing.T) {
		t.Parallel()
		sess, _ := canarySession(t)
		sess.strategy = canaryStrategy{}
		eventsDone := captureSessionEvents(sess)
		_, _ = sess.ProcessInput(context.Background(), "task", nil)
		sess.Close()
		requireBareWarning(t, <-eventsDone, "context strategy error")
	})

	t.Run("note elicitation", func(t *testing.T) {
		t.Parallel()
		sess, _ := canarySession(t)
		sess.contextMgr.CheckpointThreshold = 0
		sess.contextMgr.PreserveRecentTurns = 0
		history := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("task")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("working")),
		}
		sess.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
			return "", llm.ErrorFromHTTPStatus("canary-provider", 400, body, nil, nil)
		}
		eventsDone := captureSessionEvents(sess)
		sess.maybeElicitNoteBeforeCompaction(context.Background(), history, 0)
		sess.Close()
		requireBareWarning(t, <-eventsDone, "note elicitation failed")
	})

	t.Run("after action", func(t *testing.T) {
		t.Parallel()
		sess, _ := canarySession(t)
		sess.strategy = canaryStrategy{}
		eventsDone := captureSessionEvents(sess)
		if err := sess.notifyStrategyAfterAction(context.Background()); err != nil {
			t.Fatalf("notifyStrategyAfterAction: %v", err)
		}
		sess.Close()
		requireBareWarning(t, <-eventsDone, "strategy AfterAction error")
	})
}

func upgradeHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	hashes := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		hashes[rel] = fmt.Sprintf("%x", sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hashes
}

func TestUpgradeRunbookPreservesHistoryAndContinuesInFreshRoot(t *testing.T) {
	t.Parallel()
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	client := llm.NewClient(llm.WithRegistry(mustTestRegistryOnly(map[string]registry.Provider{
		"runbook": {Base: "openai-compatible", APIKey: "synthetic-runbook", Transport: registry.Transport{BaseURL: provider.BaseURL()}},
	})))
	profile := testOpenAICompatProfile("runbook", fakellm.ModelID, 100_000)
	workspace := t.TempDir()
	newSession := func(root string) *Session {
		t.Helper()
		session, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
			StateDir: root, ForceRealIO: true,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace)},
		})
		if err != nil {
			t.Fatal(err)
		}
		muteNoteElicitation(session)
		t.Cleanup(session.Close)
		return session
	}
	// Only the HTTP model boundary is scripted. A real write_file and communicate
	// execute in the session loop and persist their results before ProcessInput returns.
	completeTask := func(session *Session, filename string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := session.ProcessInput(ctx, "runbook-input-"+filename, nil); done <- err }()
		call, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		call.RespondToolCall("write_file", map[string]any{"file_path": filepath.Join(workspace, filename), "content": "runbook-artifact-" + filename})
		call, err = provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		call.RespondToolCall("communicate", map[string]any{"next": "send_and_end_turn", "content": "runbook-result-" + filename, "output": map[string]any{"message": "", "data": map[string]any{}, "artifacts": []string{}}})
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("scripted task did not complete")
		}
		data, err := os.ReadFile(filepath.Join(workspace, filename))
		if err != nil || string(data) != "runbook-artifact-"+filename {
			t.Fatal("task did not write its independent artifact")
		}
	}
	original := t.TempDir()
	seed := newSession(original)
	completeTask(seed, "before-upgrade.txt")
	meta := seed.Meta()
	if err := schema.SaveSessionMeta(original, meta); err != nil {
		t.Fatal(err)
	}
	seed.Close()
	before := upgradeHashes(t, original)
	copyRoot := func() string {
		t.Helper()
		root := filepath.Join(t.TempDir(), "copy")
		if err := os.CopyFS(root, os.DirFS(original)); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, upgradeHashes(t, root)) {
			t.Fatal("backup copy differs")
		}
		return root
	}
	compatible := copyRoot()
	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, compatible)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	muteNoteElicitation(restored)
	completeTask(restored, "compatible.txt")
	restored.Close()
	_, restoredEntries, _, err := transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(compatible, meta.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	var restoredInputs []string
	for _, entry := range restoredEntries {
		if entry.Turn.Kind == schema.TurnUserInput {
			restoredInputs = append(restoredInputs, entry.Turn.Message.Text())
		}
	}
	if !reflect.DeepEqual(restoredInputs, []string{"runbook-input-before-upgrade.txt", "runbook-input-compatible.txt"}) {
		t.Fatal("compatible continuation lost or replaced saved user input")
	}

	for _, watch := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy-watch-%t", watch), func(t *testing.T) {
			root := copyRoot()
			removeDelegateStoreIfPresent(t, root, meta.ID)
			events := []jobstore.Event{{Kind: jobstore.EventJobStarted, JobID: "job_legacy_delegate", Type: jobstore.JobType(jobstore.DelegateResourceType), OwnerSessionID: meta.ID}}
			if watch {
				events = append(events, jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "watch_legacy", Watch: &jobstore.WatchEvent{Generation: "wg_legacy", OwnerSessionID: meta.ID, VisibleSessionID: meta.ID, Target: "job_legacy_delegate", SendTo: meta.ID, ConfigHash: "legacy"}})
			}
			appendLegacyBootstrapEvents(t, filepath.Join(jobsDir(root, meta.ID), "jobs.jsonl"), events...)
			restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, root)
			if err != nil {
				t.Fatalf("legacy delegate state must not stop the session restoring: %v", err)
			}
			t.Cleanup(restored.Close)
			muteNoteElicitation(restored)
			completeTask(restored, fmt.Sprintf("legacy-%t.txt", watch))
			restored.Close()
			_, entries, _, err := transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(root, meta.ID), "")
			if err != nil {
				t.Fatal(err)
			}
			var inputs []string
			for _, entry := range entries {
				if entry.Turn.Kind == schema.TurnUserInput {
					inputs = append(inputs, entry.Turn.Message.Text())
				}
			}
			want := []string{"runbook-input-before-upgrade.txt", fmt.Sprintf("runbook-input-legacy-%t.txt", watch)}
			if !reflect.DeepEqual(inputs, want) {
				t.Fatalf("restored legacy session inputs = %v, want saved history kept and the new input appended", inputs)
			}
		})
	}
	freshRoot := t.TempDir()
	fresh := newSession(freshRoot)
	if fresh.ID() == meta.ID {
		t.Fatal("fresh task reused incompatible identity")
	}
	completeTask(fresh, "fresh-root.txt")
	fresh.Close()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(freshRoot, fresh.ID()), "")
	if err != nil {
		t.Fatal(err)
	}
	inputs := 0
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnUserInput {
			inputs++
			if entry.Turn.Message.Text() != "runbook-input-fresh-root.txt" {
				t.Fatal("fresh root imported old history")
			}
		}
	}
	if inputs != 1 {
		t.Fatalf("fresh root user inputs = %d", inputs)
	}
	if !reflect.DeepEqual(before, upgradeHashes(t, original)) {
		t.Fatal("upgrade rehearsal mutated original backup")
	}
	t.Log("legacy delegate and delegate-watch copies restored with the retired state ignored; compatible restore and separate fresh root completed real file-writing tasks through scripted HTTP provider")
}

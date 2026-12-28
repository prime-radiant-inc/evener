package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
				adapter.script(func(context.Context) (llm.Response, error) {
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
			for range outage / jobNotificationRetryInitialDelay {
				if !tc.visible(s) {
					t.Fatal("the refused message is not shown as waiting")
				}
				clk.Advance(jobNotificationRetryInitialDelay)
				clk.Drain()
				tries += serveAcceptedInput(s, limit)
			}
			if most := int(outage / jobNotificationRetryInitialDelay); tries > most {
				t.Errorf("%d tries in %v, want at most %d", tries, outage, most)
			}
			if calls != 0 {
				t.Errorf("%d model calls for a message the transcript does not hold", calls)
			}

			bad.Store(false)
			wakes.sent.Store(0)
			clk.Advance(jobNotificationRetryMaxDelay)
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
					adapter.script(func(context.Context) (llm.Response, error) {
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
				clk.Advance(jobNotificationRetryMaxDelay)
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
		adapter.script(func(context.Context) (llm.Response, error) {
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
	clk.Advance(jobNotificationRetryInitialDelay)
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
	clk.Advance(jobNotificationRetryMaxDelay)
	endSync()
	clk.Drain()
	if refusal := s.failedClosedRefusal(); refusal != nil {
		t.Errorf("the disk took everything, but the session stays stopped: %v", refusal)
	}

	clk.Advance(jobNotificationRetryMaxDelay)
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
		adapter.script(func(context.Context) (llm.Response, error) {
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
		clk.Advance(jobNotificationRetryMaxDelay)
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

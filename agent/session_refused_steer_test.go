package agent

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// An accepted steer whose entry the disk refused runs once the disk takes
// entries again, like a queued message, whatever turn it was sent into.

// noRoom is the room of a disk that takes no entry at all.
const noRoom = 1

// steerRun is a diskRun on a disk with a chosen room, whose store may fill up on
// its own.
type steerRun struct {
	*diskRun
	room, refused atomic.Int64
	storeFull     atomic.Bool
}

func newSteerRun(t *testing.T) *steerRun {
	t.Helper()
	r := &steerRun{diskRun: newDiskRun(t)}
	useTranscriptDisk(t, r.Session, smallRoomFs{Fs: afero.NewOsFs(), room: &r.room, refused: &r.refused})
	if err := r.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	r.clientMutations.fs = fullDiskFs{Fs: afero.NewOsFs(), full: &r.storeFull}
	return r
}

// serve is the serve loop after a wake. Without one the loop sleeps.
func (r *steerRun) serve(t *testing.T) {
	t.Helper()
	const limit = 100
	for range limit {
		if r.wakes.sent.Swap(0) == 0 {
			return
		}
		if serveAcceptedInput(r.Session, limit) == limit {
			break
		}
	}
	if r.wakes.sent.Load() != 0 {
		t.Fatal("the session tries a full disk without pause")
	}
}

// outage lets the disk refuse for d.
func (r *steerRun) outage(t *testing.T, d time.Duration) {
	t.Helper()
	for range d / jobNotificationRetryInitialDelay {
		r.clk.Advance(jobNotificationRetryInitialDelay)
		r.clk.Drain()
		r.serve(t)
	}
}

// recover gives the disk its room back. Only the session itself takes note.
func (r *steerRun) recover(t *testing.T) {
	t.Helper()
	r.room.Store(0)
	r.storeFull.Store(false)
	r.retry()
	r.serve(t)
}

func acceptLongSteer(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: longMessage()}},
	}); err != nil {
		t.Fatal(err)
	}
}

// requireSteerWaits checks that the words of the steer id wait once.
func requireSteerWaits(t *testing.T, s *Session, id string) {
	t.Helper()
	pending := s.clientMutations.snapshot().PendingExecutions[id]
	if pending.ExecutionState != "accepted" || len(pending.Input) != 1 || pending.Input[0].Text == "" || !s.hasPendingUserSteering() {
		t.Fatalf("the steer is pending as %+v, want its words waiting", pending)
	}
	if delivered := deliveredSteers(s); slices.Contains(delivered, id) {
		t.Fatal("the steer waits although the conversation holds it")
	}
}

// saidInOrder lists what the person said, by id, in the order of the transcript.
func saidInOrder(turns []schema.Turn) (ids []string) {
	for _, turn := range turns {
		if turn.ClientMutationID != "" && (turn.Kind == schema.TurnUserInput || turn.Kind == schema.TurnSteering) {
			ids = append(ids, turn.ClientMutationID)
		}
	}
	return ids
}

// requireNoFailure checks that neither the conversation nor what clients were
// told live holds a failed turn.
func (r *steerRun) requireNoFailure(t *testing.T) []schema.Turn {
	t.Helper()
	for _, ev := range r.served.settle(r.Session) {
		if data, ok := ev.Data.(events.SessionEndData); ok && data.Reason == "turn_failed" || ev.Kind == events.EventError {
			t.Errorf("clients were told of a failure: %+v", ev.Data)
		}
	}
	turns := transcriptTurnsOf(t, r.Session)
	for _, turn := range turns {
		if turn.Kind == schema.TurnFailure || turn.Kind == schema.TurnCompletion && turn.Completion.Status != schema.TurnCompleted {
			t.Errorf("the conversation holds a turn that did not complete: %+v", turn)
		}
	}
	return turns
}

// A steer sent to a session at rest waits out the full disk without a client's
// help. The tries grow rarer, ask the model nothing and leave nothing behind; what
// was accepted after the steer runs after it.
func TestASteerToARestingSessionWaitsForTheDisk(t *testing.T) {
	for name, tc := range map[string]struct {
		fill   func(*steerRun)
		accept func(*testing.T, *Session, string)
		// begins is whether the disk has room for what the turn records before
		// the steer.
		begins bool
	}{
		"the disk takes no entry":             {fill: func(r *steerRun) { r.room.Store(noRoom) }, accept: acceptSteer},
		"the disk takes small entries":        {fill: func(r *steerRun) { r.envContextPending.Store(true); r.room.Store(smallRoom) }, accept: acceptLongSteer, begins: true},
		"the disk takes no claim of the turn": {fill: func(r *steerRun) { r.storeFull.Store(true) }, accept: acceptSteer},
	} {
		for behind, acceptBehind := range map[string]func(*testing.T, *Session, string){"queued message": acceptQueued, "started turn": acceptStart} {
			for _, outage := range []time.Duration{jobNotificationRetryInitialDelay, 10 * time.Minute} {
				t.Run(fmt.Sprintf("%s/%s behind/%v", name, behind, outage), func(t *testing.T) {
					r := newSteerRun(t)
					r.answers(5)
					tc.accept(t, r.Session, "steer")
					acceptBehind(t, r.Session, "behind")
					tc.fill(r)
					r.serve(t)
					requireSteerWaits(t, r.Session, "steer")
					if begun := r.executionRecorded(r.clientMutations.snapshot().PendingExecutions["steer"].TurnID); begun != tc.begins {
						t.Fatalf("setup: the turn began to record: %t, want %t", begun, tc.begins)
					}
					recorded := r.TranscriptRecordedLength()
					r.refused.Store(0)

					r.outage(t, outage)
					if r.asked != 0 {
						t.Errorf("%d model calls while the disk refused the steer", r.asked)
					}
					if tries, most := r.refused.Load(), int64(outage/jobNotificationRetryMaxDelay)+10; tries > most {
						t.Errorf("%d tries in %v, want at most %d", tries, outage, most)
					}
					if grown := r.TranscriptRecordedLength() - recorded; grown != 0 {
						t.Errorf("the tries left %d bytes in the conversation, want none", grown)
					}
					requireSteerWaits(t, r.Session, "steer")

					r.recover(t)
					if r.asked != 2 {
						t.Errorf("%d model calls once the disk had room, want one for each message", r.asked)
					}
					turns := r.requireNoFailure(t)
					if said := saidInOrder(turns); !slices.Equal(said, []string{"steer", "behind"}) {
						t.Errorf("the conversation holds %v, want the steer and then the message behind it", said)
					}
					requireNothingOwed(t, r.Session)
				})
			}
		}
	}
}

// Nothing else takes a steer that waits for the disk: a word the person adds
// meanwhile wakes no try, and a job's notice begins no turn of its own.
func TestNothingRunsAheadOfASteerThatWaitsForTheDisk(t *testing.T) {
	r := newSteerRun(t)
	r.answers(5)
	acceptSteer(t, r.Session, "steer")
	r.room.Store(noRoom)
	r.serve(t)
	r.refused.Store(0)
	acceptQueued(t, r.Session, "behind")
	r.serve(t)
	enqueueCompletedJobNotification(t, r.Session, "job_a")
	if _, err := r.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if tries := r.refused.Load(); tries != 0 || r.asked != 0 {
		t.Errorf("%d tries and %d model calls before the disk's retry, want none", tries, r.asked)
	}
	r.recover(t)
	if said := saidInOrder(r.requireNoFailure(t)); !slices.Equal(said, []string{"steer", "behind"}) {
		t.Errorf("the conversation holds %v, want the steer and then the message behind it", said)
	}
}

// A steer into a running turn that the disk has no room for does not end the
// turn. It runs once there is room, in that turn when it still runs and in its own
// otherwise.
func TestASteerIntoARunningTurnWaitsForTheDisk(t *testing.T) {
	for name, tc := range map[string]struct {
		// last says whether the steer comes while the model gives its last answer.
		last, recovers bool
	}{
		"between two rounds":                 {},
		"during the last answer":             {last: true},
		"and there is room before turn ends": {recovers: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSteerRun(t)
			_, call := r.effectTool(effectDone)
			steered := func(next func(context.Context) (llm.Response, error)) func(context.Context) (llm.Response, error) {
				return func(ctx context.Context) (llm.Response, error) {
					acceptLongSteer(t, r.Session, "steer")
					acceptQueued(t, r.Session, "behind")
					r.room.Store(smallRoom)
					return next(ctx)
				}
			}
			if tc.last {
				r.adapter.script(steered(func(context.Context) (llm.Response, error) {
					return agenttest.CommunicateResponse(true, "the answer"), nil
				}))
			} else {
				r.adapter.script(steered(toolRound(call("c1"))))
			}
			if tc.recovers {
				r.adapter.script(func(ctx context.Context) (llm.Response, error) {
					r.room.Store(0)
					r.retry()
					return toolRound(call("c2"))(ctx)
				})
			}
			r.answers(5)
			acceptStart(t, r.Session, "work")
			r.serve(t)
			if r.refused.Load() == 0 {
				t.Fatal("setup: the disk never refused the steer")
			}
			if !tc.recovers {
				requireSteerWaits(t, r.Session, "steer")
				r.asked = 0
				r.outage(t, time.Minute)
				if r.asked != 0 {
					t.Errorf("%d model calls while the disk refused the steer", r.asked)
				}
				r.recover(t)
				if r.asked != 2 {
					t.Errorf("%d model calls once the disk had room, want one for each message", r.asked)
				}
			}
			turns := r.requireNoFailure(t)
			if said := saidInOrder(turns); !slices.Equal(said, []string{"work", "steer", "behind"}) {
				t.Errorf("the conversation holds %v, want every message once and in order", said)
			}
			own := map[string]string{}
			for _, turn := range turns {
				if turn.ClientMutationID != "" {
					own[turn.ClientMutationID] = turn.TurnID
				}
			}
			if joined := own["steer"] == own["work"]; joined != tc.recovers {
				t.Errorf("the steer stands in the running turn: %t, want %t", joined, tc.recovers)
			}
			requireNothingOwed(t, r.Session)
		})
	}
}

// A Stop while the steer waits for the disk parks it: the disk's recovery does not
// run it, the person's next message takes it along.
func TestAStopParksASteerThatWaitsForTheDisk(t *testing.T) {
	r := newSteerRun(t)
	r.answers(3)
	acceptSteer(t, r.Session, "steer")
	r.room.Store(noRoom)
	r.serve(t)
	r.outage(t, time.Second)
	if err := stopTurn(r.Session, nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	r.refused.Store(0)
	r.outage(t, time.Minute)
	if tries := r.refused.Load(); tries != 0 {
		t.Errorf("%d tries of a steer that waits for the person", tries)
	}
	r.recover(t)
	r.outage(t, time.Minute)
	if r.asked != 0 {
		t.Errorf("%d model calls after the Stop, want none before the person writes", r.asked)
	}
	requireSteerWaits(t, r.Session, "steer")

	acceptStart(t, r.Session, "next")
	r.serve(t)
	if r.asked != 1 {
		t.Errorf("%d model calls for the next message, want its one", r.asked)
	}
	if said := saidInOrder(r.requireNoFailure(t)); !slices.Equal(said, []string{"next", "steer"}) {
		t.Errorf("the conversation holds %v, want the next message with the steer", said)
	}
	requireNothingOwed(t, r.Session)
}

// No disk will ever take an entry that cannot be written. The session does not try
// it again by itself, and what comes after it does not wait.
func TestASteerThatCanNeverBeWrittenWaitsForNoDisk(t *testing.T) {
	r := newSteerRun(t)
	r.answers(3)
	tries := 0
	r.clientMutationTranscriptAppend = func(turn schema.Turn) error {
		if turn.ClientMutationID == "steer" {
			tries++
			return fmt.Errorf("injected: %w", transcript.ErrUnencodable)
		}
		return r.writeTranscriptSyncedLocked(turn)
	}
	acceptSteer(t, r.Session, "steer")
	r.serve(t)
	r.outage(t, time.Minute)
	if tries != 1 {
		t.Errorf("%d tries of a steer no disk will take, want one for its wake", tries)
	}
	requireSteerWaits(t, r.Session, "steer")
	acceptQueued(t, r.Session, "behind")
	r.serve(t)
	if said := saidInOrder(transcriptTurnsOf(t, r.Session)); !slices.Equal(said, []string{"behind"}) || r.asked != 1 {
		t.Errorf("the conversation holds %v after %d model calls, want the message behind the steer", said, r.asked)
	}
}

// The daemon may end while the steer waits. The next one runs it, once and in its
// place.
func TestASteerThatWaitsForTheDiskOutlivesItsDaemon(t *testing.T) {
	for name, tc := range map[string]struct {
		room   int64
		accept func(*testing.T, *Session, string)
		closed bool
	}{
		"killed on a disk that takes no entry":      {room: noRoom, accept: acceptSteer},
		"killed on a disk that takes small entries": {room: smallRoom, accept: acceptLongSteer},
		"closed on a disk that takes no entry":      {room: noRoom, accept: acceptSteer, closed: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSteerRun(t)
			tc.accept(t, r.Session, "steer")
			acceptQueued(t, r.Session, "behind")
			r.room.Store(tc.room)
			r.serve(t)
			r.outage(t, time.Second)
			dir := t.TempDir()
			if tc.closed {
				r.served.settle(r.Session)
			}
			copyCrashImage(t, r.stateDir, dir)

			calls := 0
			restored := restoreExecutionSessionWith(t, dir, r.ID(), countingAdapter(&calls))
			wakes := countWakes(restored)
			if wakes.sent.Load() == 0 {
				t.Error("nothing woke the waiting steer")
			}
			if err := runAcceptedInput(restored); err != nil {
				t.Fatal(err)
			}
			if calls != 2 {
				t.Errorf("%d model calls after the restart, want one for each message", calls)
			}
			if said := saidInOrder(transcriptTurnsOf(t, restored)); !slices.Equal(said, []string{"steer", "behind"}) {
				t.Errorf("the conversation holds %v, want both once and in order", said)
			}
			requireNothingOwed(t, restored)
		})
	}
}

package agent

import (
	"context"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// unreadableRun is a served session with a history it has to read back from its
// transcript before it can ask the model.
type unreadableRun struct {
	*diskRun
	loop *servedWakes
	// reader, when set, is what every open of the transcript gets.
	reader atomic.Pointer[func() (io.ReadCloser, error)]
	// waiting counts the pending timers beside the turn's.
	waiting int
}

func newUnreadableRun(t *testing.T) *unreadableRun {
	t.Helper()
	r := &unreadableRun{diskRun: newDiskRun(t)}
	recordResidentTurns(t, r.Session, plainTurns(12)...)
	if sweepResidentHistory(t, r.Session) == 0 {
		t.Fatal("setup: the whole history stayed in memory")
	}
	r.loop = serveWakesOf(r.Session)
	path, open := r.TranscriptPath(), openTranscriptFile
	openTranscriptFile = func(p, root string) (io.ReadCloser, error) {
		if reader := r.reader.Load(); reader != nil && p == path {
			return (*reader)()
		}
		return open(p, root)
	}
	t.Cleanup(func() { openTranscriptFile = open })
	r.waiting = r.clk.BlockedCount()
	return r
}

func (r *unreadableRun) readsGive(give func() (io.ReadCloser, error)) { r.reader.Store(&give) }

func refusedRead() (io.ReadCloser, error) {
	return nil, &fs.PathError{Op: "open", Path: "transcript.jsonl", Err: syscall.EIO}
}

// start runs what the session has accepted, and returns how that ends.
func (r *unreadableRun) start(t *testing.T) (ended chan error) {
	ended = make(chan error, 1)
	go func() { ended <- r.loop.run(t) }()
	return ended
}

// waitsForDisk returns once the turn that tells ended waits for the disk.
func (r *unreadableRun) waitsForDisk(t *testing.T, ended chan error) {
	t.Helper()
	waits := make(chan struct{})
	go func() {
		r.clk.BlockUntil(r.waiting + 1)
		close(waits)
	}()
	select {
	case <-waits:
	case err := <-ended:
		t.Fatalf("the turn ended instead of waiting for the disk: %v", err)
	}
}

// retryRead lets the turn that tells ended read again.
func (r *unreadableRun) retryRead(t *testing.T, ended chan error) {
	t.Helper()
	r.waitsForDisk(t, ended)
	r.clk.Advance(jobNotificationRetryMaxDelay)
}

// requireEnd checks that the turn of the message id ended once, with status.
func (r *unreadableRun) requireEnd(t *testing.T, id string, status schema.TurnCompletionStatus) {
	t.Helper()
	turns := transcriptTurnsOf(t, r.Session)
	message := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.ClientMutationID == id })
	if message < 0 {
		t.Fatalf("history has no message %q", id)
	}
	if got := completionsOf(turns, turns[message].TurnID); !slices.Equal(got, []schema.TurnCompletionStatus{status}) {
		t.Errorf("completions of %q = %v, want one %s", id, got, status)
	}
}

// A message whose turn cannot read its history back waits for the disk, and is
// answered once, without another word from anybody, when the disk reads again.
func TestATurnWaitsForADiskThatRefusesToReadItsHistory(t *testing.T) {
	for name, retries := range map[string]int{"a short outage": 1, "a long outage": 100} {
		t.Run(name, func(t *testing.T) {
			r := newUnreadableRun(t)
			r.answers(3)
			r.readsGive(refusedRead)
			acceptStart(t, r.Session, "first")
			ended := r.start(t)
			for range retries {
				r.retryRead(t, ended)
			}
			r.waitsForDisk(t, ended)
			acceptQueued(t, r.Session, "second")
			r.reader.Store(nil)
			r.clk.Advance(jobNotificationRetryMaxDelay)
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			if r.asked != 2 {
				t.Errorf("%d model calls for two messages", r.asked)
			}
			requireNothingOwed(t, r.Session)
			if ran := messageTurns(t, r.Session, "first", "second"); !slices.Equal(ran, []string{"first", "second"}) {
				t.Errorf("the messages ran as %v, want each once, in their order", ran)
			}
		})
	}
}

// A disk that refuses every read for longer than that ends the turn with its
// error, and so does at once a history that is damaged or gone. The next message
// runs when the history can be read.
func TestATurnWhoseHistoryStaysUnreadableFails(t *testing.T) {
	for name, tc := range map[string]struct {
		read    func() (io.ReadCloser, error)
		retries int
	}{
		"the disk refuses every read": {read: refusedRead, retries: int(10 * time.Minute / jobNotificationRetryMaxDelay)},
		"the history is damaged":      {read: func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(strings.Repeat("?", 1<<20))), nil }},
		"the history is gone":         {read: func() (io.ReadCloser, error) { return nil, fs.ErrNotExist }},
	} {
		t.Run(name, func(t *testing.T) {
			r := newUnreadableRun(t)
			r.answers(3)
			r.readsGive(tc.read)
			acceptStart(t, r.Session, "first")
			ended := r.start(t)
			for range tc.retries {
				r.retryRead(t, ended)
			}
			<-ended
			r.reader.Store(nil)
			if r.asked != 0 {
				t.Errorf("%d model calls without the history", r.asked)
			}
			r.requireEnd(t, "first", schema.TurnFailed)
			requireNothingOwed(t, r.Session)

			acceptStart(t, r.Session, "next")
			if err := r.loop.run(t); err != nil {
				t.Fatal(err)
			}
			if r.asked != 1 {
				t.Errorf("%d model calls for the next message, want 1", r.asked)
			}
			r.requireEnd(t, "next", schema.TurnCompleted)
		})
	}
}

// A Stop ends the wait for the disk.
func TestAStopEndsTheWaitForARefusedRead(t *testing.T) {
	r := newUnreadableRun(t)
	r.answers(2)
	r.readsGive(refusedRead)
	acceptStart(t, r.Session, "first")
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		_, _, err := r.ProcessClientMutationStart(ctx, nil)
		ended <- err
	}()
	r.waitsForDisk(t, ended)
	if _, err := r.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, cancel); err != nil {
		t.Fatalf("the Stop was refused: %v", err)
	}
	<-ended
	r.reader.Store(nil)
	if r.asked != 0 {
		t.Errorf("%d model calls for a stopped turn", r.asked)
	}
	r.requireEnd(t, "first", schema.TurnInterrupted)
	requireNothingOwed(t, r.Session)
}

// The answer of a turn stands when the disk refuses only what is read behind it.
func TestAnAnsweredTurnCompletesWhenTheDiskRefusesToReadBehindIt(t *testing.T) {
	r := newUnreadableRun(t)
	// The answer waits for the disk, so the turn goes on from it without a request
	// that would have read the history.
	r.adapter.script(r.answerOnAFullDisk)
	r.answers(2)
	acceptStart(t, r.Session, "first")
	_ = r.loop.run(t)
	r.requireStopped(t)
	r.heal()
	r.readsGive(refusedRead)
	if err := r.loop.run(t); err != nil {
		t.Fatal(err)
	}
	if r.asked != 0 {
		t.Errorf("%d model calls for a turn that had its answer", r.asked)
	}
	r.reader.Store(nil)
	r.requireEnd(t, "first", schema.TurnCompleted)
	requireNothingOwed(t, r.Session)
	if n := countTurns(transcriptTurnsOf(t, r.Session), recordedKind(schema.TurnCommunicate)); n != 1 {
		t.Errorf("history holds %d answers, want 1", n)
	}
}

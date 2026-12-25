package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// A Stop can come before the turn it ends has recorded the message it was
// accepted for. The person sent that message, so it stands in the conversation
// as a turn that was stopped, the way it does when the Stop comes a moment
// later; it does not run and does not wait to run.

func stopTurn(s *Session, cancelAndWait func()) error {
	return stopTurnAs(s, "stop", cancelAndWait)
}

func stopTurnAs(s *Session, id string, cancelAndWait func()) error {
	_, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: id}, cancelAndWait)
	return err
}

// stopClaimedStart runs the accepted start and stops it once it is claimed,
// before its turn records anything, the way the daemon does: the Stop cancels
// the runner and waits for it.
func stopClaimedStart(t *testing.T, s *Session) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, stopped := make(chan struct{}), make(chan error, 1)
	s.cfg.testOnly.clientMutationStartAnnounced = func() {
		s.cfg.testOnly.clientMutationStartAnnounced = nil
		go func() { stopped <- stopTurn(s, func() { cancel(); <-done }) }()
		<-ctx.Done()
	}
	_, _, _ = s.ProcessClientMutationStart(ctx, nil)
	close(done)
	if err := <-stopped; err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// messageEntries counts the entries that hold id's message and names the turn
// of the last one.
func messageEntries(turns []schema.Turn, id string) (count int, turnID string) {
	for _, entry := range turns {
		if entry.Kind == schema.TurnUserInput && entry.ClientMutationID == id {
			count++
			turnID = entry.TurnID
		}
	}
	return count, turnID
}

// requireStoppedStart checks that id's message stands in the conversation once,
// as a turn that was stopped, that the model is told of the interruption once,
// and that its record owes nothing more.
func requireStoppedStart(t *testing.T, s *Session, id string) {
	t.Helper()
	turns := transcriptTurnsOf(t, s)
	count, turnID := messageEntries(turns, id)
	if count != 1 {
		t.Fatalf("the conversation holds the stopped message %d times, want once", count)
	}
	if ends := completionsOf(turns, turnID); !slices.Equal(ends, []schema.TurnCompletionStatus{schema.TurnInterrupted}) {
		t.Errorf("the stopped turn ended with completions %v, want one interrupted", ends)
	}
	interruptions := 0
	for _, entry := range turns {
		if entry.SteeringKind == events.SteeringKindInterrupted && entry.OwningTurnID == turnID {
			interruptions++
		}
	}
	if interruptions != 1 {
		t.Errorf("the model is told of %d interruptions of the stopped turn, want one", interruptions)
	}
	disk := messagesOnDisk(t, s)
	if pending, ok := disk.PendingExecutions[id]; ok {
		t.Errorf("the recorded message is still pending: %+v", pending)
	}
	if record := disk.Journal[id]; record.OperationState != clientMutationOperationTerminal || record.ExecutionState != "interrupted" || len(record.Payload) != 0 {
		t.Errorf("the recorded message's journal record = %+v, want it settled as interrupted", record)
	}
}

func messageOrder(turns []schema.Turn) (order []string) {
	for _, entry := range turns {
		if entry.Kind == schema.TurnUserInput {
			order = append(order, entry.ClientMutationID)
		}
	}
	return order
}

func TestAStopKeepsTheMessageOfAStartThatRecordedNothing(t *testing.T) {
	for name, stop := range map[string]func(*testing.T, *Session){
		"before the start is claimed": func(t *testing.T, s *Session) {
			t.Helper()
			if err := stopTurn(s, nil); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		},
		"after the start is claimed": stopClaimedStart,
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			calls := 0
			adapter.script(func(context.Context) (llm.Response, error) {
				calls++
				return agenttest.CommunicateResponse(true, "answered"), nil
			})
			acceptStart(t, s, "first")
			wakes.sent.Store(0)
			stop(t, s)
			if messages, _ := messageEntries(transcriptTurnsOf(t, s), "first"); messages == 0 && wakes.sent.Load() == 0 {
				t.Error("the message is not recorded, and nothing woke the daemon to record it")
			}
			if state := s.WireState(); state != string(SessionIdle) {
				t.Errorf("the stopped session reports %q, want it idle", state)
			}

			acceptStart(t, s, "next")
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("run what waits: %v", err)
			}
			if calls != 1 {
				t.Errorf("%d model calls, want one: the stopped message does not run", calls)
			}
			evs := served.settle(s)
			requireStoppedStart(t, s, "first")
			requireNothingOwed(t, s)
			turns := transcriptTurnsOf(t, s)
			if order := messageOrder(turns); !slices.Equal(order, []string{"first", "next"}) {
				t.Errorf("the conversation holds the messages %v, want the stopped one before the next", order)
			}
			_, turnID := messageEntries(turns, "first")
			announced, ended := 0, []string(nil)
			for _, ev := range evs {
				switch data := ev.Data.(type) {
				case events.UserInputData:
					if data.ClientMutationID == "first" && data.StableTurnID == turnID {
						announced++
					}
				case events.ExecutionEndedData:
					if data.TurnID == turnID {
						ended = append(ended, data.Status)
					}
				}
			}
			if announced != 1 || !slices.Equal(ended, []string{string(schema.TurnInterrupted)}) {
				t.Errorf("clients heard the stopped message %d times and its turn end %v, want once and interrupted", announced, ended)
			}
		})
	}
}

// The daemon can die anywhere between accepting the Stop and settling the
// message. A read of the files shows the words until the transcript holds them,
// and each resume leaves the message recorded once.
func TestAResumeKeepsTheMessageOfAStoppedStart(t *testing.T) {
	const id = "stopped"
	dir, images := t.TempDir(), t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	image := func(point string) {
		if err := os.CopyFS(filepath.Join(images, point), os.DirFS(dir)); err != nil {
			t.Errorf("copy the files at %q: %v", point, err)
		}
	}
	s.clientMutationFailureRecoveryFault = func(boundary string) error {
		image(boundary)
		return nil
	}
	acceptStart(t, s, id)
	if err := stopTurn(s, func() { image("stop_accepted") }); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	image("stop_finished")
	if err := runAcceptedInput(s); err != nil {
		t.Fatalf("run what waits: %v", err)
	}
	s.Close()

	for point, recorded := range map[string]bool{
		"stop_accepted": false, "stop_finished": false, "before_user": false,
		"after_user": true, "after_interruption": true,
	} {
		t.Run(point, func(t *testing.T) {
			state := filepath.Join(images, point)
			_, pending, err := ReadPersistedClientMutationProjection(t.Context(), state, s.ID())
			if err != nil {
				t.Fatalf("read the files: %v", err)
			}
			if recorded && len(pending) != 0 {
				t.Errorf("a recorded message is reported as pending too: %+v", pending)
			}
			if !recorded && (len(pending) != 1 || pending[0].ClientMutationID != id ||
				pending[0].ExecutionState != appwire.PendingMutationEnded ||
				len(pending[0].Input) != 1 || pending[0].Input[0].Text != id) {
				t.Errorf("the files of a stopped message report %+v, want its words, as input that ended", pending)
			}
			for range 2 {
				restored := restoreQueuePersistTestSession(t, state, s.ID())
				if err := runAcceptedInput(restored); err != nil {
					t.Errorf("run what waits: %v", err)
				}
				restored.Close()
				requireStoppedStart(t, restored, id)
				requireNothingOwed(t, restored)
			}
		})
	}
}

// A daemon that does not know of stopped starts reads the saved one as a start
// that failed: it looks at the pending entry and the failure note, not at how
// the journal says the message ended. It records the message once, runs
// nothing, and settles it.
func TestADaemonThatKnowsOnlyFailedStartsRecordsAStoppedOne(t *testing.T) {
	const id = "stopped"
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	acceptStart(t, s, id)
	if err := stopTurn(s, nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	s.Close()
	stored, err := newClientMutationStoreFS(afero.NewOsFs(), dir, s.ID(), clientMutationFaults{})
	if err != nil {
		t.Fatalf("open the saved journal: %v", err)
	}
	if err := stored.mutate(func(snapshot *clientMutationSnapshot) error {
		pending, record := snapshot.PendingExecutions[id], snapshot.Journal[id]
		if pending.ExecutionState != "failureRecording" || len(pending.Input) != 1 || pending.Input[0].Text != id || record.Failure == nil {
			t.Errorf("saved as %+v with failure note %+v, want what a failed start leaves", pending, record.Failure)
		}
		record.ExecutionState = pending.ExecutionState
		snapshot.Journal[id] = record
		return nil
	}); err != nil {
		t.Fatalf("read the journal as such a daemon does: %v", err)
	}
	for range 2 {
		restored := restoreQueuePersistTestSession(t, dir, s.ID())
		if err := runAcceptedInput(restored); err != nil {
			t.Errorf("run what waits: %v", err)
		}
		restored.Close()
		turns := transcriptTurnsOf(t, restored)
		count, turnID := messageEntries(turns, id)
		if ends := completionsOf(turns, turnID); count != 1 || !slices.Equal(ends, []schema.TurnCompletionStatus{schema.TurnFailed}) {
			t.Errorf("the conversation holds the message %d times with completions %v, want once and failed", count, ends)
		}
		if slices.ContainsFunc(turns, func(entry schema.Turn) bool { return entry.Kind == schema.TurnAssistant }) {
			t.Error("the stopped message ran")
		}
		requireNothingOwed(t, restored)
	}
}

// The entry reaches the transcript before the store marks it. A message whose
// mark is missing is recorded all the same, so nothing writes it again.
func TestAStopDoesNotRepeatARecordedMessage(t *testing.T) {
	const id = "recorded"
	dir, image := t.TempDir(), filepath.Join(t.TempDir(), "crashed")
	s := newQueuePersistTestSession(t, dir)
	acceptStart(t, s, id)
	openAcceptedStart(t, s)
	if err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		pending, record := snapshot.PendingExecutions[id], snapshot.Journal[id]
		pending.ExecutionState, record.ExecutionState = "claimed", "claimed"
		snapshot.PendingExecutions[id], snapshot.Journal[id] = pending, record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := stopTurn(s, func() {
		if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
			t.Errorf("copy the files: %v", err)
		}
	}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	restored := restoreQueuePersistTestSession(t, image, s.ID())
	for name, session := range map[string]*Session{"live": s, "resumed": restored} {
		if err := runAcceptedInput(session); err != nil {
			t.Errorf("%s: run what waits: %v", name, err)
		}
		session.Close()
		if messages, _ := messageEntries(transcriptTurnsOf(t, session), id); messages != 1 {
			t.Errorf("%s: the conversation holds the message %d times, want once", name, messages)
		}
		requireNothingOwed(t, session)
	}
}

// A disk that refuses the record does not refuse the Stop. The words stay in
// the store and in view, and the disk's next retry records them ahead of the
// message sent after them.
func TestAStoppedMessageWaitsForTheDisk(t *testing.T) {
	for name, refuse := range map[string]func(bad *atomic.Bool) guardedFs{
		"no room for the entry": func(bad *atomic.Bool) guardedFs {
			return guardedFs{Fs: afero.NewOsFs(), write: func() error {
				if bad.Load() {
					return syscall.ENOSPC
				}
				return nil
			}}
		},
		"no sync of the entry": func(bad *atomic.Bool) guardedFs {
			return guardedFs{Fs: afero.NewOsFs(), sync: func() error {
				if bad.Load() {
					return syscall.EIO
				}
				return nil
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			wakes := countWakes(s)
			var bad atomic.Bool
			useTranscriptDisk(t, s, refuse(&bad))
			calls := 0
			adapter.script(func(context.Context) (llm.Response, error) {
				calls++
				return agenttest.CommunicateResponse(true, "answered"), nil
			})
			acceptStart(t, s, "first")
			bad.Store(true)
			if err := stopTurn(s, nil); err != nil {
				t.Fatalf("Stop on a disk that refuses the record: %v", err)
			}
			acceptStart(t, s, "next")
			for range 4 {
				_ = runAcceptedInput(s)
				if pending, ok := projectedClientMutation(s, "first"); !ok || len(pending.Input) != 1 || pending.Input[0].Text != "first" {
					t.Fatalf("the words of the stopped message are gone: %+v", pending)
				}
				clk.Advance(jobNotificationRetryMaxDelay)
				clk.Drain()
			}
			if calls != 0 {
				t.Errorf("%d model calls while the record of the stopped message is owed", calls)
			}

			bad.Store(false)
			_ = runAcceptedInput(s)
			wakes.sent.Store(0)
			clk.Advance(jobNotificationRetryMaxDelay)
			clk.Drain()
			if _, owed := projectedClientMutation(s, "first"); owed && wakes.sent.Load() == 0 {
				t.Error("nothing woke the daemon to record the stopped message")
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatalf("run what waits: %v", err)
			}
			if calls != 1 {
				t.Errorf("%d model calls once the disk worked, want one, for the next message", calls)
			}
			served.settle(s)
			requireStoppedStart(t, s, "first")
			requireNothingOwed(t, s)
			if order := messageOrder(transcriptTurnsOf(t, s)); !slices.Equal(order, []string{"first", "next"}) {
				t.Errorf("the conversation holds the messages %v, want the stopped one before the next", order)
			}
		})
	}
}

// smallRoomFs is the real filesystem on a disk that has room for writes of at
// most room bytes, and for every write once that is zero.
type smallRoomFs struct {
	afero.Fs
	room    *atomic.Int64
	refused *atomic.Int64
}

func (fs smallRoomFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return smallRoomFile{File: f, disk: fs}, nil
}

type smallRoomFile struct {
	afero.File
	disk smallRoomFs
}

func (f smallRoomFile) Write(p []byte) (int, error) {
	if room := f.disk.room.Load(); room != 0 && int64(len(p)) > room {
		f.disk.refused.Add(1)
		return 0, syscall.ENOSPC
	}
	return f.File.Write(p)
}

// The session's small entries fit in smallRoom, a longMessage does not.
const smallRoom = 32 << 10

func longMessage() string { return strings.Repeat("long ", smallRoom/2) }

func acceptLongStart(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: id, ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: longMessage()}},
	}); err != nil {
		t.Fatal(err)
	}
}

func queueLongMessage(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: longMessage()}},
	}); err != nil {
		t.Fatal(err)
	}
}

// A disk may have room for the small entries of a turn and not for its message.
// The message waits, the tries grow rarer and leave nothing behind, and it
// stands in the conversation once when the disk has room. A message that does
// not run keeps its turn open until then.
func TestAMessageTheDiskHasNoRoomForWaits(t *testing.T) {
	stopFirst := func(t *testing.T, s *Session) {
		t.Helper()
		if err := stopTurn(s, nil); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	}
	failStart := func(_ *testing.T, s *Session) {
		s.clientMutationPreAppendFailure = func(schema.Turn) error { return errors.New("injected failure") }
	}
	for name, tc := range map[string]struct {
		accept func(*testing.T, *Session, string)
		after  func(*testing.T, *Session)
		ends   []schema.TurnCompletionStatus
	}{
		"stopped before the start is claimed": {accept: acceptLongStart, after: stopFirst, ends: []schema.TurnCompletionStatus{schema.TurnInterrupted}},
		"stopped after the start is claimed":  {accept: acceptLongStart, after: stopClaimedStart, ends: []schema.TurnCompletionStatus{schema.TurnInterrupted}},
		"the start failed":                    {accept: acceptLongStart, after: failStart, ends: []schema.TurnCompletionStatus{schema.TurnFailed}},
		"the start runs":                      {accept: acceptLongStart, after: func(*testing.T, *Session) {}, ends: []schema.TurnCompletionStatus{schema.TurnFailed, schema.TurnCompleted}},
		"the queued message runs":             {accept: queueLongMessage, after: func(*testing.T, *Session) {}, ends: []schema.TurnCompletionStatus{schema.TurnFailed, schema.TurnCompleted}},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			served := serveFailClosedSession(s)
			countWakes(s)
			var room, refused atomic.Int64
			room.Store(smallRoom)
			useTranscriptDisk(t, s, smallRoomFs{Fs: afero.NewOsFs(), room: &room, refused: &refused})
			calls := 0
			adapter.script(func(context.Context) (llm.Response, error) {
				calls++
				return agenttest.CommunicateResponse(true, "answered"), nil
			})
			tc.accept(t, s, "first")
			tc.after(t, s)
			const limit = 100
			serveAcceptedInput(s, limit)
			refused.Store(0)
			recorded := s.TranscriptRecordedLength()
			const outage = 10 * time.Second
			for range outage / jobNotificationRetryInitialDelay {
				clk.Advance(jobNotificationRetryInitialDelay)
				clk.Drain()
				serveAcceptedInput(s, limit)
			}
			if tries := refused.Load(); tries == 0 || tries > 10 {
				t.Errorf("%d tries in %v, want a few", tries, outage)
			}
			if grown := s.TranscriptRecordedLength() - recorded; grown != 0 {
				t.Errorf("the tries left %d bytes in the transcript, want none", grown)
			}
			waiting := s.clientMutations.snapshot()
			input := waiting.PendingExecutions["first"].Input
			for _, entry := range waiting.InputQueue {
				input = append(input, entry.Input...)
			}
			if len(input) != 1 || input[0].Text != longMessage() {
				t.Fatal("the words of the message are gone, or wait twice")
			}
			if calls != 0 {
				t.Errorf("%d model calls for a message the transcript does not hold", calls)
			}

			room.Store(0)
			clk.Advance(jobNotificationRetryMaxDelay)
			clk.Drain()
			serveAcceptedInput(s, limit)
			if want := map[bool]int{true: 1}[slices.Contains(tc.ends, schema.TurnCompleted)]; calls != want {
				t.Errorf("%d model calls once the disk had room, want %d", calls, want)
			}
			served.settle(s)
			turns := transcriptTurnsOf(t, s)
			messages, turnID := messageEntries(turns, "first")
			if ends := completionsOf(turns, turnID); messages != 1 || !slices.Equal(ends, tc.ends) {
				t.Errorf("the conversation holds the message %d times in a turn with completions %v, want once and %v", messages, ends, tc.ends)
			}
			requireNothingOwed(t, s)
		})
	}
}

// A disk that refuses the record does not refuse the resume either: the person
// opens the session, sees the words, and the session records them once it can.
func TestAResumeOpensWhileTheDiskRefusesAStoppedMessage(t *testing.T) {
	const id = "stopped"
	for name, left := range map[string]int64{"no room": 1, "room for small entries": smallRoom} {
		t.Run(name, func(t *testing.T) {
			s, _ := newExecutionSession(t)
			acceptLongStart(t, s, id)
			if err := stopTurn(s, nil); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			s.Close()
			var room, refused atomic.Int64
			room.Store(left)
			restored := restoreExecutionSessionOn(t, s.stateDir, s.ID(), &executionAdapter{}, func(r *Session) {
				useTranscriptDisk(t, r, smallRoomFs{Fs: afero.NewOsFs(), room: &room, refused: &refused})
			})
			if refused.Load() == 0 {
				t.Fatal("setup: the resume did not try to record the message")
			}
			if pending, ok := projectedClientMutation(restored, id); !ok || len(pending.Input) != 1 || pending.Input[0].Text != longMessage() {
				t.Error("the words of the stopped message are gone")
			}
			if state := restored.WireState(); state != string(SessionIdle) {
				t.Errorf("the resumed session reports %q, want it idle", state)
			}
			if wakes := countWakes(restored); wakes.sent.Load() == 0 {
				t.Error("nothing wakes the daemon to record the message")
			}
			room.Store(0)
			if err := runAcceptedInput(restored); err != nil {
				t.Fatalf("run what waits: %v", err)
			}
			restored.Close()
			requireStoppedStart(t, restored, id)
			requireNothingOwed(t, restored)
		})
	}
}

// The record of a stopped message is no turn that a person could mean with the
// next Stop: that one stops the message waiting behind it.
func TestAStopWhileAStoppedMessageIsRecordedStopsTheNextOne(t *testing.T) {
	s, adapter := newExecutionSession(t)
	countWakes(s)
	adapter.script(func(context.Context) (llm.Response, error) {
		t.Error("a stopped message ran")
		return agenttest.CommunicateResponse(true, "answered"), nil
	})
	acceptStart(t, s, "first")
	if err := stopTurn(s, nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	acceptStart(t, s, "second")
	pressed := false
	s.clientMutationFailureRecoveryFault = func(boundary string) error {
		if boundary == "before_user" && !pressed {
			pressed = true
			if err := stopTurnAs(s, "stop again", nil); err != nil {
				t.Errorf("Stop while a message is recorded: %v", err)
			}
		}
		return nil
	}
	for range 2 {
		if err := runAcceptedInput(s); err != nil {
			t.Fatalf("run what waits: %v", err)
		}
	}
	if !pressed {
		t.Fatal("setup: the stopped message was not recorded at rest")
	}
	s.Close()
	requireStoppedStart(t, s, "first")
	requireStoppedStart(t, s, "second")
	requireNothingOwed(t, s)
	if order := messageOrder(transcriptTurnsOf(t, s)); !slices.Equal(order, []string{"first", "second"}) {
		t.Errorf("the conversation holds the messages %v, want them in the order they were sent", order)
	}
}

// failLongStart fails a start whose message the disk has no room for, so the
// session owes its record.
func failLongStart(t *testing.T, s *Session, id string) {
	t.Helper()
	acceptLongStart(t, s, id)
	s.clientMutationPreAppendFailure = func(schema.Turn) error { return errors.New("injected failure") }
	_, _, _ = s.ProcessClientMutationStart(context.Background(), nil)
	s.clientMutationPreAppendFailure = nil
	if !s.owesClientInput() {
		t.Fatal("setup: the failed message is recorded")
	}
}

// Clients list a message as pending until the session tells them something new.
// One recorded after its turn failed is announced once it is pending no more.
func TestAFailedMessageRecordedLaterIsAnnounced(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, _ := newFailClosedSessionWithClock(t, nil, clk)
	countWakes(s)
	var room, refused atomic.Int64
	room.Store(smallRoom)
	useTranscriptDisk(t, s, smallRoomFs{Fs: afero.NewOsFs(), room: &room, refused: &refused})
	drained := make(chan struct{})
	var messages, failures int
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		switch data := ev.Data.(type) {
		case events.UserInputData:
			messages++
			if _, listed := projectedClientMutation(s, data.ClientMutationID); listed {
				t.Error("the message is announced while it is still pending")
			}
		case events.ErrorData:
			if messages > 0 {
				failures++
			}
		}
	}, func() { close(drained) })
	failLongStart(t, s, "failed")
	room.Store(0)
	clk.Advance(jobNotificationRetryMaxDelay)
	clk.Drain()
	if err := runAcceptedInput(s); err != nil {
		t.Fatalf("run what waits: %v", err)
	}
	s.Close()
	<-drained
	requireNothingOwed(t, s)
	if messages != 1 || failures != 1 {
		t.Errorf("clients heard the message %d times and then its failure %d times, want both once", messages, failures)
	}
}

// Nothing overtakes a message whose record the disk refuses: neither the
// messages queued behind it nor what the session starts for itself. Input it was
// handed goes back to who handed it in.
func TestNothingOvertakesAMessageThatWaitsForItsRecord(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, adapter := newFailClosedSessionWithClock(t, nil, clk)
	served := serveFailClosedSession(s)
	countWakes(s)
	var room, refused atomic.Int64
	room.Store(smallRoom)
	useTranscriptDisk(t, s, smallRoomFs{Fs: afero.NewOsFs(), room: &room, refused: &refused})
	calls := 0
	for range 10 {
		adapter.script(func(context.Context) (llm.Response, error) {
			calls++
			return agenttest.CommunicateResponse(true, "answered"), nil
		})
	}
	failLongStart(t, s, "failed")
	acceptQueued(t, s, "queued")
	for _, started := range []struct {
		name   string
		kind   EntryKind
		handed bool
	}{
		{"a wake", EntryNotification, false},
		{"a goal continuation", EntryGoalContinuation, false},
		{"a recovery turn", EntryRuntime, true},
		{"a delegate's news", EntryDelegateAttention, true},
		{"input handed in", EntryUserInput, true},
	} {
		if _, err := s.ProcessInputKind(context.Background(), "go on", nil, started.kind); (err != nil) != started.handed {
			t.Errorf("%s: the refusal is %v, want one: %v", started.name, err, started.handed)
		}
	}
	// The disk refuses its next retry too, and the daemon looks for queued
	// messages first.
	clk.Advance(jobNotificationRetryMaxDelay)
	clk.Drain()
	_, _, _ = s.ProcessPendingUserInput(context.Background(), nil)
	if order := messageOrder(transcriptTurnsOf(t, s)); calls != 0 || len(order) != 0 {
		t.Errorf("%d model calls and the messages %q ahead of the one before them", calls, order)
	}
	room.Store(0)
	clk.Advance(jobNotificationRetryMaxDelay)
	clk.Drain()
	if err := runAcceptedInput(s); err != nil {
		t.Fatalf("run what waits: %v", err)
	}
	served.settle(s)
	if order := messageOrder(transcriptTurnsOf(t, s)); !slices.Equal(order, []string{"failed", "queued"}) {
		t.Errorf("the conversation holds the messages %q, want them in the order they were sent", order)
	}
	requireNothingOwed(t, s)
}

// A goal set while the session still owes the conversation a message begins once
// the disk has taken that message.
func TestAGoalBeginsAfterTheMessageThatWaitsForItsRecord(t *testing.T) {
	clk := agenttest.NewFakeClock()
	s, _ := newFailClosedSessionWithClock(t, nil, clk)
	countWakes(s)
	var room, refused atomic.Int64
	room.Store(smallRoom)
	useTranscriptDisk(t, s, smallRoomFs{Fs: afero.NewOsFs(), room: &room, refused: &refused})
	failLongStart(t, s, "failed")
	var kicked []string
	s.SetKickFunc(func(prompt string) { kicked = append(kicked, prompt) })
	if _, err := s.SetGoal(context.Background(), "ship the feature"); err != nil || len(kicked) != 1 {
		t.Fatalf("setup: SetGoal = %v with %d continuations, want one", err, len(kicked))
	}
	if _, err := s.ProcessInputKind(context.Background(), kicked[0], nil, EntryGoalContinuation); err != nil {
		t.Fatalf("goal continuation: %v", err)
	}
	if len(kicked) != 1 {
		t.Fatal("the goal is sent again before the disk took the message")
	}
	room.Store(0)
	clk.Advance(jobNotificationRetryMaxDelay)
	clk.Drain()
	for range 2 {
		if err := runAcceptedInput(s); err != nil {
			t.Fatalf("run what waits: %v", err)
		}
	}
	requireNothingOwed(t, s)
	if len(kicked) != 2 {
		t.Errorf("the goal was sent %d times, want once more after the message", len(kicked))
	}
}

// The answer to a question ends like any other message a Stop caught before its
// turn recorded it. The conversation holds the answer, so it stops asking, and
// the agent reads the answer with the person's next message.
func TestAStoppedAnswerClosesItsQuestion(t *testing.T) {
	const answer = "use the second one"
	s, dir := newAskStateSession(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
		},
		func(req llm.Request) llm.Response {
			if !conversationRequestContains(req, answer) {
				t.Error("the request of the next message does not carry the stopped answer")
			}
			return agenttest.FinalResponse("answered")
		},
	)
	driveAsk(t, s)
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "answer", Input: []appwire.InputItem{{Type: "text", Text: answer}},
	}); err != nil {
		t.Fatalf("accept the answer: %v", err)
	}
	if err := stopTurn(s, nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	image := filepath.Join(t.TempDir(), "crashed")
	if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
		t.Fatalf("copy the files: %v", err)
	}
	if err := runAcceptedInput(s); err != nil {
		t.Fatalf("run what waits: %v", err)
	}
	for name, session := range map[string]*Session{"live": s, "resumed": restoreAskSession(t, s.Meta(), image)} {
		requireStoppedStart(t, session, "answer")
		if open := session.askPendingCount(); open != 0 || session.State() != SessionIdle {
			t.Errorf("%s: %d questions open in state %q, want none at rest", name, open, session.State())
		}
	}
	acceptStart(t, s, "next")
	if err := runAcceptedInput(s); err != nil {
		t.Fatalf("run the next message: %v", err)
	}
}

// An answer whose turn failed closes its question once the conversation holds
// it, however late the disk takes it: live as in a session that a resume opened
// since.
func TestAFailedAnswerRecordedLaterClosesItsQuestion(t *testing.T) {
	s, dir := newAskStateSession(t, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
	})
	driveAsk(t, s)
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "answer", Input: []appwire.InputItem{{Type: "text", Text: "use the second one"}},
	}); err != nil {
		t.Fatalf("accept the answer: %v", err)
	}
	s.clientMutationPreAppendFailure = func(schema.Turn) error { return errors.New("injected failure") }
	refused := false
	s.clientMutationFailureRecoveryFault = func(boundary string) error {
		if boundary == "before_user" && !refused {
			refused = true
			return errors.New("the disk refuses the message")
		}
		return nil
	}
	_, _, _ = s.ProcessClientMutationStart(context.Background(), nil)
	if !refused || !s.owesClientInput() || s.askPendingCount() != 1 {
		t.Fatalf("setup: the answer is not owed, or its question is closed (%d open)", s.askPendingCount())
	}
	if err := s.recordOwedClientInputAtRest(); err != nil {
		t.Fatalf("record the answer: %v", err)
	}
	image := filepath.Join(t.TempDir(), "crashed")
	if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
		t.Fatalf("copy the files: %v", err)
	}
	for name, session := range map[string]*Session{"live": s, "resumed": restoreAskSession(t, s.Meta(), image)} {
		if open := session.askPendingCount(); open != 0 || session.State() != SessionIdle {
			t.Errorf("%s: %d questions open in state %q, want none at rest", name, open, session.State())
		}
	}
}

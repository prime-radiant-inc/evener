package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

func TestExecutionFrontierAdvancesAtFirstRecordedEntry(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	s.beginExecution("turn_m101")
	if got := s.LatestExecutionTurnID(); got != "" {
		t.Fatalf("unrecorded execution frontier = %q", got)
	}
	rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("first async record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != rec.Turn.TurnID {
		t.Fatalf("recorded frontier = %q, want committed execution %q", got, rec.Turn.TurnID)
	}
}

func TestExecutionFirstRecordSignalOncePerExecution(t *testing.T) {
	t.Parallel()
	for _, door := range []transcript.Door{transcript.DoorBuffered, transcript.DoorDurable, transcript.DoorSynced} {
		t.Run([]string{"buffered", "durable", "synced"}[door], func(t *testing.T) {
			s, _ := newExecutionSession(t)
			s.beginExecution("turn_m102")
			w := s.attachedTranscript()
			for i := range 2 {
				rec, err := w.Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Door: door, Place: transcript.PlaceSession})
				if err != nil || !rec.Recorded {
					t.Fatalf("record %d = %+v, %v", i, rec, err)
				}
			}
			s.completeExecution(schema.TurnCompleted)
			s.Close()
			var signals int
			for ev := range s.Events() {
				if ev.Kind == events.EventExecutionFirstRecorded {
					signals++
				}
			}
			if signals != 1 {
				t.Fatalf("first-record signals = %d, want 1", signals)
			}
			if got := s.LatestExecutionTurnID(); got != "turn_m102" {
				t.Fatalf("completed execution frontier = %q", got)
			}
		})
	}
}

func TestExecutionFrontierPreservesInternalListenerOnHookReplacement(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	var oldCalls, newCalls int
	s.SetTranscriptRecordedFunc(func(transcript.Record) { oldCalls++ })
	s.SetTranscriptRecordedFunc(func(transcript.Record) { newCalls++ })
	s.beginExecution("turn_m103")
	if rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync}); err != nil || !rec.Recorded {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if oldCalls != 0 || newCalls != 1 {
		t.Fatalf("replaced hook calls = %d, current calls = %d", oldCalls, newCalls)
	}
	s.SetTranscriptRecordedFunc(nil)
	s.completeExecution(schema.TurnCompleted)
	s.beginExecution("turn_m104")
	if rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync}); err != nil || !rec.Recorded {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != "turn_m104" || newCalls != 1 {
		t.Fatalf("frontier after removing external hook = %q, calls = %d", got, newCalls)
	}
}

func TestExecutionFrontierIgnoresPreservedFirstEntryCopies(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	s.beginExecution("turn_m105")
	w := s.attachedTranscript()
	if rec, err := w.Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Place: transcript.PlaceSession}); err != nil || !rec.Recorded {
		t.Fatalf("first record = %+v, %v", rec, err)
	}
	ordinal := uint64(1)
	preserved := schema.Turn{Kind: schema.TurnSteering, TurnID: "turn_m99", TurnKind: schema.TurnSpanExecution, OriginalOrdinal: &ordinal}
	if rec, err := w.Record(preserved, transcript.RecordOptions{Place: transcript.PlaceVerbatim}); err != nil || !rec.Recorded {
		t.Fatalf("preserved record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != "turn_m105" {
		t.Fatalf("frontier after preserved copy = %q", got)
	}
}

func TestExecutionFrontierSeedsIdleRestore(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "opaque-input", nil); err != nil {
		t.Fatal(err)
	}
	var want string
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.OriginalOrdinal == nil && turn.TurnKind == schema.TurnSpanExecution {
			want = turn.TurnID
		}
	}
	if want == "" {
		t.Fatal("fixture recorded no execution")
	}
	meta := s.Meta()
	s.Close()
	restored, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir: s.stateDir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	if got := restored.LatestExecutionTurnID(); got != want {
		t.Errorf("idle restored frontier = %q, want %q", got, want)
	}
	restored.Close()
	for ev := range restored.Events() {
		if ev.Kind != events.EventSessionStart {
			continue
		}
		start := ev.Data.(events.SessionStartData)
		if start.LatestExecutionSequence == 0 || (events.ExecutionFrontier{TurnID: start.LatestExecutionTurnID, Sequence: start.LatestExecutionSequence}) != restored.LatestExecutionFrontier() {
			t.Fatalf("restored start lost atomic frontier pair: start=%+v pair=%+v", start, restored.LatestExecutionFrontier())
		}
		encoded, err := json.Marshal(ev.Data)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Frontier string `json:"latest_execution_turn_id"`
		}
		if err := json.Unmarshal(encoded, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Frontier != want {
			t.Errorf("restored start frontier = %q, want %q", payload.Frontier, want)
		}
		return
	}
	t.Fatal("restored session emitted no start seed")
}

func TestExecutionFrontierSeedUsesNewestOriginalExecution(t *testing.T) {
	t.Parallel()
	ordinal := uint64(1)
	entries := []transcript.Entry{
		{Turn: schema.Turn{TurnID: "turn_m1", TurnKind: schema.TurnSpanExecution}},
		{Turn: schema.Turn{TurnID: "turn_m2", TurnKind: schema.TurnSpanExecution}},
		{Turn: schema.Turn{TurnID: "later-prelude", TurnKind: schema.TurnSpanPrelude}},
		{Turn: schema.Turn{TurnID: "turn_m1", TurnKind: schema.TurnSpanExecution, OriginalOrdinal: &ordinal}},
		{Turn: schema.Turn{TurnID: "later-gap", TurnKind: schema.TurnSpanGap}},
	}
	for _, tc := range []struct {
		name, committed string
		pending         []string
		want            string
	}{
		{name: "empty", want: "turn_m2"},
		{name: "commit-wins", committed: "turn_m3", want: "turn_m3"},
		{name: "queued-commit-wins", pending: []string{"turn_m3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := executionAnnouncements{committed: events.ExecutionFrontier{TurnID: tc.committed}, pending: tc.pending}
			a.seed(transcript.EntriesOf(entries))
			if got := a.snapshot().TurnID; got != tc.want {
				t.Fatalf("seed frontier = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExecutionFrontierPairSeedAndCommitOrder(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	seed := []transcript.Entry{{Turn: schema.Turn{TurnID: "turn_m501", TurnKind: schema.TurnSpanExecution}}}
	s.announcements.seed(transcript.EntriesOf(seed))
	want := events.ExecutionFrontier{TurnID: "turn_m501", Sequence: 1}
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("seed pair=%+v want=%+v", got, want)
	}
	s.announcements.seed(transcript.EntriesOf([]transcript.Entry{{Turn: schema.Turn{TurnID: "stale-seed", TurnKind: schema.TurnSpanExecution}}}))
	fs := installFrontierTestWriter(t, s)
	s.beginExecution("turn_m502")
	fs.mu.Lock()
	fs.failSyncs = 1 // Successful rollback, so no whole line is recorded.
	fs.mu.Unlock()
	w := s.attachedTranscript()
	rec, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Door: transcript.DoorSynced, Place: transcript.PlaceAsync})
	if rec.Recorded || !errors.Is(err, errFrontierFileFault) {
		t.Fatalf("failed record did not exercise rollback: rec=%+v err=%v", rec, err)
	}
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("seed retry, unrecorded execution or rollback advanced pair: got=%+v want=%+v", got, want)
	}
	rec, err = w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("retry first record=%+v err=%v", rec, err)
	}
	want = events.ExecutionFrontier{TurnID: "turn_m502", Sequence: 2}
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("commit pair=%+v want=%+v", got, want)
	}
	ordinal := uint64(1)
	for _, turn := range []schema.Turn{
		{Kind: schema.TurnSteering},
		{Kind: schema.TurnSteering, TurnID: "copied-old", TurnKind: schema.TurnSpanExecution, OriginalOrdinal: &ordinal},
		{Kind: schema.TurnSteering, TurnID: "gap", TurnKind: schema.TurnSpanGap},
	} {
		if rec, err := w.Record(turn, transcript.RecordOptions{Place: transcript.PlaceVerbatim}); err != nil || !rec.Recorded {
			t.Fatalf("non-first record=%+v err=%v", rec, err)
		}
	}
	s.completeExecution(schema.TurnCompleted)
	s.beginExecution("turn_m503")
	s.announcements.seed(transcript.EntriesOf(seed))
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("copy, gap, completion, unrecorded start or stale seed changed pair: got=%+v want=%+v", got, want)
	}
}

func TestExecutionFrontierPairConcurrentCommits(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	w := s.attachedTranscript()
	for round := 1; round <= 4; round++ {
		id := fmt.Sprintf("turn_m%d", 510+round)
		s.beginExecution(id)
		start := make(chan struct{})
		errors := make(chan error, 8)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				rec, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
				if err != nil || !rec.Recorded {
					errors <- fmt.Errorf("record=%+v err=%w", rec, err)
					return
				}
				want := events.ExecutionFrontier{TurnID: id, Sequence: uint64(round)}
				if got := s.LatestExecutionFrontier(); got != want {
					errors <- fmt.Errorf("atomic pair=%+v want=%+v", got, want)
				}
			})
		}
		close(start)
		wg.Wait()
		close(errors)
		for err := range errors {
			t.Error(err)
		}
		s.completeExecution(schema.TurnCompleted)
	}
}

func TestExecutionFrontierSequenceNeverEntersEventJSON(t *testing.T) {
	t.Parallel()
	for _, sequence := range []uint64{0, 42} {
		start := events.SessionStartData{LatestExecutionTurnID: "turn_m520", LatestExecutionSequence: sequence}
		encoded, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 3 || string(fields["latest_execution_turn_id"]) != `"turn_m520"` || string(fields["profile"]) != `""` || string(fields["model"]) != `""` {
			t.Fatalf("sequence=%d changed SessionStart JSON keys: %s", sequence, encoded)
		}
		pair, err := json.Marshal(events.ExecutionFrontier{TurnID: "turn_m520", Sequence: sequence})
		if err != nil || string(pair) != `{"turn_id":"turn_m520"}` {
			t.Fatalf("sequence=%d escaped pair: %s err=%v", sequence, pair, err)
		}
	}
}

func TestExecutionFrontierAnnouncementsDrainInOrder(t *testing.T) {
	t.Parallel()
	var noSink executionAnnouncements
	if wake, started := noSink.enableWake(false); wake != nil || started {
		t.Fatalf("enableWake without a sink = %v, %t; want no channel", wake, started)
	}
	if noSink.queue(nil, "turn_m700", false) {
		t.Fatal("queue without a wake channel reported an announcement")
	}

	var a executionAnnouncements
	wake, started := a.enableWake(true)
	if !started || wake == nil {
		t.Fatalf("enableWake with a sink = %v, %t; want a new channel", wake, started)
	}
	if again, started := a.enableWake(true); started || again != wake {
		t.Fatalf("second enableWake = %v, %t; want the existing channel", again, started)
	}
	queueReadable := func(turnID string) {
		t.Helper()
		if !a.queue(wake, turnID, false) {
			t.Fatalf("queue %q did not request an announcement", turnID)
		}
		select {
		case wake <- struct{}{}:
		default:
			t.Fatalf("wake for %q was already full", turnID)
		}
	}
	queueReadable("turn_m701")
	if !a.queue(wake, "turn_m702", false) {
		t.Fatal("second readable queue did not request an announcement")
	}
	select {
	case wake <- struct{}{}:
		t.Fatal("a second buffered wake was queued instead of coalescing")
	default:
	}
	<-wake
	pending, stopped, held := a.drain()
	if held || stopped || !slices.Equal(pending, []string{"turn_m701", "turn_m702"}) {
		t.Fatalf("drain = %v, stopped=%t, held=%t; want commit order", pending, stopped, held)
	}
	if pending, stopped, held := a.drain(); held || stopped || len(pending) != 0 {
		t.Fatalf("second drain = %v, stopped=%t, held=%t; want empty", pending, stopped, held)
	}
	queueReadable("turn_m703")
	<-wake
	if pending, stopped, held := a.drain(); held || stopped || !slices.Equal(pending, []string{"turn_m703"}) {
		t.Fatalf("later drain = %v, stopped=%t, held=%t; want only the new execution", pending, stopped, held)
	}
}

func TestExecutionFrontierAnnouncementsDeferredStartupSuccess(t *testing.T) {
	t.Parallel()
	a := executionAnnouncements{startupPending: true}
	wake, started := a.enableWake(true)
	if !started {
		t.Fatal("startup announcement state did not create a wake channel")
	}
	if !a.queue(wake, "turn_m711", false) {
		t.Fatal("readable startup turn was not announced")
	}
	if a.queue(wake, "turn_m712", true) {
		t.Fatal("deferred startup turn was announced before publication")
	}
	if pending, stopped, held := a.drain(); !held || stopped || len(pending) != 0 {
		t.Fatalf("held startup drain = %v, stopped=%t, held=%t; want held alone", pending, stopped, held)
	}
	if gotWake, newest, ok := a.advanceReadable(); !ok || gotWake != wake || newest != "turn_m712" {
		t.Fatalf("publication handoff = %v, %q, %t; want wake and newest deferred", gotWake, newest, ok)
	}
	if a.queue(wake, "turn_m713", true) {
		t.Fatal("second deferred turn was announced before publication")
	}
	a.releaseStartup(context.Background(), true)
	select {
	case <-wake:
	default:
		t.Fatal("startup release did not wake the emitter")
	}
	pending, stopped, held := a.drain()
	if held || stopped || !slices.Equal(pending, []string{"turn_m711", "turn_m712"}) {
		t.Fatalf("released drain = %v, stopped=%t, held=%t; want readable pair in order", pending, stopped, held)
	}
	if pending, stopped, held := a.drain(); held || stopped || len(pending) != 0 {
		t.Fatalf("deferred turn leaked into released drain: %v, stopped=%t, held=%t", pending, stopped, held)
	}
	if gotWake, newest, ok := a.advanceReadable(); !ok || gotWake != wake || newest != "turn_m713" {
		t.Fatalf("runtime handoff = %v, %q, %t; want wake and newest deferred", gotWake, newest, ok)
	}
	if pending, stopped, held := a.drain(); held || stopped || !slices.Equal(pending, []string{"turn_m713"}) {
		t.Fatalf("runtime deferred drain = %v, stopped=%t, held=%t; want deferred turn", pending, stopped, held)
	}
}

func TestExecutionFrontierAnnouncementsDeferredStartupAbort(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"start-not-published", "constructor-abort"} {
		t.Run(action, func(t *testing.T) {
			a := executionAnnouncements{startupPending: true}
			wake, started := a.enableWake(true)
			if !started {
				t.Fatal("startup announcement state did not create a wake channel")
			}
			if !a.queue(wake, "turn_m721", false) {
				t.Fatal("readable startup turn was not queued")
			}
			if a.queue(wake, "turn_m722", true) {
				t.Fatal("deferred startup turn was announced before publication")
			}
			if _, _, ok := a.advanceReadable(); !ok {
				t.Fatal("publication handoff did not expose the deferred turn")
			}
			if a.queue(wake, "turn_m723", true) {
				t.Fatal("late deferred startup turn was announced before publication")
			}
			switch action {
			case "start-not-published":
				a.releaseStartup(context.Background(), false)
			case "constructor-abort":
				a.stop()
			}
			select {
			case <-wake:
			default:
				t.Fatalf("%s did not wake the emitter", action)
			}
			if pending, stopped, held := a.drain(); !held || !stopped || len(pending) != 0 {
				t.Fatalf("aborted startup drain = %v, stopped=%t, held=%t; want stopped with nothing consumed", pending, stopped, held)
			}
			a.mu.Lock()
			pending, deferred := len(a.pending), len(a.deferred)
			a.mu.Unlock()
			if pending != 0 || deferred != 0 {
				t.Fatalf("aborted startup retained pending=%d deferred=%d", pending, deferred)
			}
			if a.queue(wake, "turn_m724", false) {
				t.Fatal("aborted startup queued a readable execution")
			}
			if _, _, ok := a.advanceReadable(); ok {
				t.Fatal("aborted startup advanced readable executions")
			}
			a.releaseStartup(context.Background(), true)
			select {
			case <-wake:
				t.Fatalf("%s signaled again after abort", action)
			default:
			}
		})
	}
}

func TestExecutionFrontierAnnouncementsRuntimeStopDrainsDeferred(t *testing.T) {
	t.Parallel()
	var a executionAnnouncements
	wake, started := a.enableWake(true)
	if !started {
		t.Fatal("runtime announcement state did not create a wake channel")
	}
	if a.queue(wake, "turn_m741", true) {
		t.Fatal("deferred turn was announced before publication")
	}
	wake <- struct{}{}
	a.stop()
	select {
	case <-wake:
	default:
		t.Fatal("runtime stop did not preserve the buffered wake")
	}
	select {
	case <-wake:
		t.Fatal("runtime stop queued a second wake instead of coalescing")
	default:
	}
	if pending, stopped, held := a.drain(); held || !stopped || !slices.Equal(pending, []string{"turn_m741"}) {
		t.Fatalf("runtime stop drain = %v, stopped=%t, held=%t; want deferred turn drained on exit", pending, stopped, held)
	}
}

// cancelOnAnnouncementLock cancels a startup context when the announcement
// leaf is acquired. Installed on that mutex's tracer alone, it makes a context
// check outside the lock observe a live context.
type cancelOnAnnouncementLock struct {
	cancel context.CancelFunc
}

func (o cancelOnAnnouncementLock) lockAcquired(*lockIdentity, lockAccess, sync.Locker) { o.cancel() }
func (cancelOnAnnouncementLock) lockReleased(*lockIdentity, lockAccess, sync.Locker)   {}

func TestExecutionFrontierAnnouncementsStartupReleaseChecksContextUnderLeaf(t *testing.T) {
	t.Parallel()
	a := executionAnnouncements{startupPending: true}
	a.mu.name("executionAnnouncements.mu", &lockTracer{})
	wake, started := a.enableWake(true)
	if !started {
		t.Fatal("startup announcement state did not create a wake channel")
	}
	if !a.queue(wake, "turn_m751", false) {
		t.Fatal("readable startup turn was not queued")
	}
	if a.queue(wake, "turn_m752", true) {
		t.Fatal("deferred startup turn was announced before publication")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("startup context was not live before release: %v", err)
	}
	var observer lockObserver = cancelOnAnnouncementLock{cancel: cancel}
	a.mu.tracer.observer.Store(&observer)
	a.releaseStartup(ctx, true)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("acquiring the announcement leaf did not cancel the startup context: %v", ctx.Err())
	}
	if pending, stopped, held := a.drain(); !held || !stopped || len(pending) != 0 {
		t.Fatalf("canceled startup release = %v, stopped=%t, held=%t; want stopped with nothing consumed", pending, stopped, held)
	}
	a.mu.Lock()
	pending, deferred := len(a.pending), len(a.deferred)
	a.mu.Unlock()
	if pending != 0 || deferred != 0 {
		t.Fatalf("canceled startup release retained pending=%d deferred=%d", pending, deferred)
	}
	select {
	case <-wake:
	default:
		t.Fatal("canceled startup release did not wake the emitter")
	}
}

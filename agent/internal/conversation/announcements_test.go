package conversation

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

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
			a := ExecutionAnnouncements{committed: events.ExecutionFrontier{TurnID: tc.committed}, pending: tc.pending}
			a.Seed(transcript.EntriesOf(entries))
			if got := a.Snapshot().TurnID; got != tc.want {
				t.Fatalf("seed frontier = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExecutionFrontierAnnouncementsDrainInOrder(t *testing.T) {
	t.Parallel()
	var noSink ExecutionAnnouncements
	if wake, started := noSink.EnableWake(false); wake != nil || started {
		t.Fatalf("enableWake without a sink = %v, %t; want no channel", wake, started)
	}
	if noSink.Queue(nil, "turn_m700", false) {
		t.Fatal("queue without a wake channel reported an announcement")
	}

	var a ExecutionAnnouncements
	wake, started := a.EnableWake(true)
	if !started || wake == nil {
		t.Fatalf("enableWake with a sink = %v, %t; want a new channel", wake, started)
	}
	for _, sink := range []bool{true, false} {
		if again, started := a.EnableWake(sink); started || again != wake {
			t.Fatalf("EnableWake(%t) = %v, %t; want the existing channel", sink, again, started)
		}
	}
	queueReadable := func(turnID string) {
		t.Helper()
		if !a.Queue(wake, turnID, false) {
			t.Fatalf("queue %q did not request an announcement", turnID)
		}
		select {
		case wake <- struct{}{}:
		default:
			t.Fatalf("wake for %q was already full", turnID)
		}
	}
	queueReadable("turn_m701")
	if !a.Queue(wake, "turn_m702", false) {
		t.Fatal("second readable queue did not request an announcement")
	}
	select {
	case wake <- struct{}{}:
		t.Fatal("a second buffered wake was queued instead of coalescing")
	default:
	}
	<-wake
	pending, stopped, held := a.Drain()
	if held || stopped || !slices.Equal(pending, []string{"turn_m701", "turn_m702"}) {
		t.Fatalf("drain = %v, stopped=%t, held=%t; want commit order", pending, stopped, held)
	}
	if pending, stopped, held := a.Drain(); held || stopped || len(pending) != 0 {
		t.Fatalf("second drain = %v, stopped=%t, held=%t; want empty", pending, stopped, held)
	}
	queueReadable("turn_m703")
	<-wake
	if pending, stopped, held := a.Drain(); held || stopped || !slices.Equal(pending, []string{"turn_m703"}) {
		t.Fatalf("later drain = %v, stopped=%t, held=%t; want only the new execution", pending, stopped, held)
	}
}

func TestExecutionFrontierAnnouncementsDeferredStartupSuccess(t *testing.T) {
	t.Parallel()
	a := NewExecutionAnnouncements()
	wake, started := a.EnableWake(true)
	if !started {
		t.Fatal("startup announcement state did not create a wake channel")
	}
	if !a.Queue(wake, "turn_m711", false) {
		t.Fatal("readable startup turn was not announced")
	}
	if a.Queue(wake, "turn_m712", true) {
		t.Fatal("deferred startup turn was announced before publication")
	}
	if pending, stopped, held := a.Drain(); !held || stopped || len(pending) != 0 {
		t.Fatalf("held startup drain = %v, stopped=%t, held=%t; want held alone", pending, stopped, held)
	}
	if gotWake, newest, ok := a.AdvanceReadable(); !ok || gotWake != wake || newest != "turn_m712" {
		t.Fatalf("publication handoff = %v, %q, %t; want wake and newest deferred", gotWake, newest, ok)
	}
	if a.Queue(wake, "turn_m713", true) {
		t.Fatal("second deferred turn was announced before publication")
	}
	a.ReleaseStartup(context.Background(), true)
	select {
	case <-wake:
	default:
		t.Fatal("startup release did not wake the emitter")
	}
	pending, stopped, held := a.Drain()
	if held || stopped || !slices.Equal(pending, []string{"turn_m711", "turn_m712"}) {
		t.Fatalf("released drain = %v, stopped=%t, held=%t; want readable pair in order", pending, stopped, held)
	}
	if pending, stopped, held := a.Drain(); held || stopped || len(pending) != 0 {
		t.Fatalf("deferred turn leaked into released drain: %v, stopped=%t, held=%t", pending, stopped, held)
	}
	if gotWake, newest, ok := a.AdvanceReadable(); !ok || gotWake != wake || newest != "turn_m713" {
		t.Fatalf("runtime handoff = %v, %q, %t; want wake and newest deferred", gotWake, newest, ok)
	}
	if pending, stopped, held := a.Drain(); held || stopped || !slices.Equal(pending, []string{"turn_m713"}) {
		t.Fatalf("runtime deferred drain = %v, stopped=%t, held=%t; want deferred turn", pending, stopped, held)
	}
}

func TestExecutionFrontierAnnouncementsDeferredStartupAbort(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"start-not-published", "constructor-abort"} {
		t.Run(action, func(t *testing.T) {
			a := NewExecutionAnnouncements()
			wake, started := a.EnableWake(true)
			if !started {
				t.Fatal("startup announcement state did not create a wake channel")
			}
			if !a.Queue(wake, "turn_m721", false) {
				t.Fatal("readable startup turn was not queued")
			}
			if a.Queue(wake, "turn_m722", true) {
				t.Fatal("deferred startup turn was announced before publication")
			}
			if _, _, ok := a.AdvanceReadable(); !ok {
				t.Fatal("publication handoff did not expose the deferred turn")
			}
			if a.Queue(wake, "turn_m723", true) {
				t.Fatal("late deferred startup turn was announced before publication")
			}
			switch action {
			case "start-not-published":
				a.ReleaseStartup(context.Background(), false)
			case "constructor-abort":
				a.Stop()
			}
			select {
			case <-wake:
			default:
				t.Fatalf("%s did not wake the emitter", action)
			}
			if pending, stopped, held := a.Drain(); !held || !stopped || len(pending) != 0 {
				t.Fatalf("aborted startup drain = %v, stopped=%t, held=%t; want stopped with nothing consumed", pending, stopped, held)
			}
			a.mu.Lock()
			pending, deferred := len(a.pending), len(a.deferred)
			a.mu.Unlock()
			if pending != 0 || deferred != 0 {
				t.Fatalf("aborted startup retained pending=%d deferred=%d", pending, deferred)
			}
			if a.Queue(wake, "turn_m724", false) {
				t.Fatal("aborted startup queued a readable execution")
			}
			if _, _, ok := a.AdvanceReadable(); ok {
				t.Fatal("aborted startup advanced readable executions")
			}
			a.ReleaseStartup(context.Background(), true)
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
	var a ExecutionAnnouncements
	wake, started := a.EnableWake(true)
	if !started {
		t.Fatal("runtime announcement state did not create a wake channel")
	}
	if a.Queue(wake, "turn_m741", true) {
		t.Fatal("deferred turn was announced before publication")
	}
	wake <- struct{}{}
	a.Stop()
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
	if pending, stopped, held := a.Drain(); held || !stopped || !slices.Equal(pending, []string{"turn_m741"}) {
		t.Fatalf("runtime stop drain = %v, stopped=%t, held=%t; want deferred turn drained on exit", pending, stopped, held)
	}
}

// cancelOnAnnouncementLock cancels a startup context when the announcement
// leaf is acquired. Installed on that mutex's tracer alone, it makes a context
// check outside the lock observe a live context.
type cancelOnAnnouncementLock struct {
	cancel context.CancelFunc
}

func (o cancelOnAnnouncementLock) Acquired(*locktrace.Identity, locktrace.Access, sync.Locker) {
	o.cancel()
}
func (cancelOnAnnouncementLock) Released(*locktrace.Identity, locktrace.Access, sync.Locker) {}

func TestExecutionFrontierAnnouncementsStartupReleaseChecksContextUnderLeaf(t *testing.T) {
	t.Parallel()
	a := NewExecutionAnnouncements()
	a.mu.Name("executionAnnouncements.mu", &locktrace.Tracer{})
	wake, started := a.EnableWake(true)
	if !started {
		t.Fatal("startup announcement state did not create a wake channel")
	}
	if !a.Queue(wake, "turn_m751", false) {
		t.Fatal("readable startup turn was not queued")
	}
	if a.Queue(wake, "turn_m752", true) {
		t.Fatal("deferred startup turn was announced before publication")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("startup context was not live before release: %v", err)
	}
	var observer locktrace.Observer = cancelOnAnnouncementLock{cancel: cancel}
	a.mu.Tracer.Observer.Store(&observer)
	a.ReleaseStartup(ctx, true)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("acquiring the announcement leaf did not cancel the startup context: %v", ctx.Err())
	}
	if pending, stopped, held := a.Drain(); !held || !stopped || len(pending) != 0 {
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

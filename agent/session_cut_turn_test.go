package agent

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// diskRun is a served session whose transcript stands on a disk that can fill
// up, and whose model answers whatever round no test scripted.
type diskRun struct {
	*Session
	adapter *agenttest.ExecutionAdapter
	clk     *agenttest.FakeClock
	served  *servedEvents
	wakes   *wakeCounter
	full    atomic.Bool
	// asked counts the model calls no test scripted.
	asked int
}

func newDiskRun(t *testing.T) *diskRun {
	t.Helper()
	clk := agenttest.NewFakeClock()
	return newDiskRunWithClock(t, clk, clk)
}

func newDiskRunWithClock(t *testing.T, clk *agenttest.FakeClock, sessionClock clock.Clock) *diskRun {
	t.Helper()
	s, adapter := newFailClosedSessionWithClock(t, nil, sessionClock)
	r := &diskRun{Session: s, adapter: adapter, clk: clk, served: serveFailClosedSession(s), wakes: countWakes(s)}
	useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: &r.full})
	return r
}

// A durability retry sleeps independently of the disk retry's AfterFunc.
// Observe that specific sleep after it is armed; unrelated session timers
// cannot satisfy this handshake.
type diskSleepClock struct {
	*agenttest.FakeClock
	armed chan struct{}
}

func (c *diskSleepClock) Sleep(d time.Duration) {
	wake := c.After(d)
	c.armed <- struct{}{}
	<-wake
}

// answers scripts n rounds that each answer and end the turn.
func (r *diskRun) answers(n int) {
	for range n {
		r.adapter.Script(func(context.Context) (llm.Response, error) {
			r.asked++
			return agenttest.CommunicateResponse(true, "the answer"), nil
		})
	}
}

// fillBehind fills the disk once an entry matching last is recorded.
func (r *diskRun) fillBehind(last func(schema.Turn) bool) {
	r.SetTranscriptRecordedFunc(func(rec transcript.Record) {
		if last(rec.Turn) {
			r.full.Store(true)
		}
	})
}

// retry lets the session's next retry of its disk run.
func (r *diskRun) retry() {
	r.clk.Advance(backoff.MaxDelay)
	r.clk.Drain()
}

// heal gives the disk back, for good.
func (r *diskRun) heal() {
	r.SetTranscriptRecordedFunc(nil)
	r.wakes.sent.Store(0)
	r.asked = 0
	r.full.Store(false)
	r.retry()
}

// requireStopped checks that the disk stopped the session.
func (r *diskRun) requireStopped(t *testing.T) {
	t.Helper()
	if r.failedClosedRefusal() == nil {
		t.Fatal("setup: the full disk did not stop the session")
	}
}

// requireWentOn checks the turn that ran the message id: the message was
// recorded once, the turn reopened once and completed once, the client was shown
// exactly the messages history holds, and the model reads one result for every
// call.
func (r *diskRun) requireWentOn(t *testing.T, id string) []schema.Turn {
	t.Helper()
	r.mu.Lock()
	var messages []llm.Message
	for _, turn := range r.history {
		messages = append(messages, turn.Message)
	}
	r.mu.Unlock()
	requireOneAnswerPerCall(t, messages)
	requireNothingOwed(t, r.Session)

	var shown, recorded []string
	for _, ev := range r.served.settle(t, r.Session) {
		if data, ok := ev.Data.(events.CommunicateData); ok {
			shown = append(shown, data.Message)
		}
	}
	turns := transcriptTurnsOf(t, r.Session)
	if ran := messageTurns(t, r.Session, id); !slices.Equal(ran, []string{id}) {
		t.Errorf("the message is recorded as %v, want it once", ran)
	}
	reopened := 0
	for _, turn := range turns {
		switch turn.Kind {
		case schema.TurnReopen:
			reopened++
		case schema.TurnCommunicate:
			recorded = append(recorded, turn.Communicate.Message)
		}
	}
	if reopened != 1 {
		t.Errorf("the turn was reopened %d times, want once", reopened)
	}
	if !slices.Equal(shown, recorded) {
		t.Errorf("the client was shown %q, history holds %q", shown, recorded)
	}
	return turns
}

// A turn the disk cut short goes on by itself once the disk takes entries
// again, however long that takes: no client says another word, the message and
// every output of the turn are there once, and the model is asked only for what
// it had not said yet.
func TestATurnTheDiskCutShortGoesOnByItself(t *testing.T) {
	progress := toolRound(sayCall("c1", "working", schema.CommunicateNextSendAndContinue))
	for name, tc := range map[string]struct {
		last      func(schema.Turn) bool
		delivered map[string]bool
		unknown   []string
		// asks counts the model calls left for the turn once the disk is back.
		asks int
	}{
		"behind its message":                 {last: recordedKind(schema.TurnUserInput), delivered: map[string]bool{"c1": true}, asks: 1},
		"behind the model's reply":           {last: recordedKind(schema.TurnAssistant), unknown: []string{"c1"}, asks: 1},
		"behind a message to the person":     {last: recordedMessage("c1"), delivered: map[string]bool{"c1": true}},
		"behind the results of a tool round": {last: recordedKind(schema.TurnToolResults), delivered: map[string]bool{"c1": true}},
	} {
		for origin, accept := range map[string]func(*testing.T, *Session, string){"started": acceptStart, "queued": acceptQueued} {
			for outage, retries := range map[string]int{"a short outage": 0, "a long outage": 5} {
				t.Run(name+"/"+origin+"/"+outage, func(t *testing.T) {
					r := newDiskRun(t)
					r.fillBehind(tc.last)
					r.adapter.Script(progress)
					r.answers(3)
					accept(t, r.Session, "work")
					_ = runAcceptedInput(r.Session)
					r.requireStopped(t)
					r.asked = 0
					for range retries {
						r.retry()
						if err := runAcceptedInput(r.Session); !errors.Is(err, ErrTranscriptFailedClosed) {
							t.Fatalf("input on a full disk = %v, want the fail-closed refusal", err)
						}
					}
					if r.asked != 0 {
						t.Fatalf("%d model calls on a full disk", r.asked)
					}

					r.heal()
					if r.wakes.sent.Load() == 0 {
						t.Fatal("the disk takes entries again, but nothing woke the turn")
					}
					if err := runAcceptedInput(r.Session); err != nil {
						t.Fatalf("the turn did not go on: %v", err)
					}
					if r.asked != tc.asks {
						t.Errorf("%d model calls once the disk was back, want %d", r.asked, tc.asks)
					}
					requireToolOutcomes(t, r.requireWentOn(t, "work"), tc.delivered, tc.unknown)
				})
			}
		}
	}
}

// A writer the disk broke in the middle of an entry, or whose entry it took but
// could not sync, cuts the turn short the same way, and what the file holds is
// not written again.
func TestATurnABrokenEntryCutShortGoesOnByItself(t *testing.T) {
	for name, tc := range map[string]struct {
		asks      int
		breakDisk func(*testing.T, *diskRun) (syncs func())
	}{
		"torn": {asks: 1, breakDisk: func(t *testing.T, r *diskRun) func() {
			tearToolResults(t, r.Session)
			return nil
		}},
		"unsynced": {breakDisk: func(t *testing.T, r *diskRun) func() {
			var broken atomic.Bool
			useTranscriptDisk(t, r.Session, fullDiskFs{Fs: unsyncableFs{Fs: afero.NewOsFs(), broken: &broken}, full: &r.full})
			r.fillBehind(func(turn schema.Turn) bool {
				if turn.Kind == schema.TurnAssistant {
					broken.Store(true)
				}
				return recordedMessage("c1")(turn)
			})
			return func() { broken.Store(false) }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			clk := &diskSleepClock{FakeClock: agenttest.NewFakeClock(), armed: make(chan struct{}, 1)}
			r := newDiskRunWithClock(t, clk.FakeClock, clk)
			syncs := tc.breakDisk(t, r)
			r.adapter.Script(toolRound(sayCall("c1", "working", schema.CommunicateNextSendAndContinue)))
			r.answers(3)
			acceptStart(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			if syncs != nil {
				<-clk.armed
			}
			r.heal()
			if syncs != nil {
				r.requireStopped(t)
				// The first durability retry still found the broken sync. Wait
				// for its next sleep before healing and advancing again.
				<-clk.armed
				syncs()
				r.retry()
				r.sendersWG.Wait()
			}
			if err := runAcceptedInput(r.Session); err != nil {
				t.Fatalf("the turn did not go on: %v", err)
			}
			if r.asked != tc.asks {
				t.Errorf("%d model calls once the disk was back, want %d", r.asked, tc.asks)
			}
			requireToolOutcomes(t, r.requireWentOn(t, "work"), map[string]bool{"c1": true}, nil)
		})
	}
}

// recordedCall matches the model's reply that holds the call id.
func recordedCall(id string) func(schema.Turn) bool {
	return func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnAssistant && slices.ContainsFunc(conversation.AssistantToolCalls(turn.Message), func(call llm.ToolCallData) bool { return call.ID == id })
	}
}

// effectTool registers a tool that counts its runs, and returns the call of it
// under id.
func (r *diskRun) effectTool(run func(context.Context) (any, error)) (runs map[string]int, call func(id string) llm.ToolCallData) {
	runs = map[string]int{}
	r.registerTool("effect", "Count executions by call ID.", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		id, _ := args.(map[string]any)["id"].(string)
		runs[id]++
		return run(ctx)
	})
	return runs, func(id string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "effect", Arguments: []byte(`{"id":"` + id + `"}`), Type: "function"}
	}
}

func effectDone(context.Context) (any, error) { return "done", nil }

// No tool of a turn the disk cut short runs twice, however long the disk refuses
// entries: a result the disk refused is recorded when the disk is back, a tool
// whose call it refused runs only then, and where nothing kept the result, the
// model reads that the outcome is unknown.
func TestAToolIsNotRunAgainBecauseTheDiskCutItsTurnShort(t *testing.T) {
	for name, tc := range map[string]struct {
		last             func(schema.Turn) bool
		outage           int
		ran              int // how many of the two rounds' tools ran before the disk was back
		stopped, restart bool
	}{
		"the results of the last one were refused":                          {last: recordedCall("c2"), ran: 2},
		"the results of the last one were refused for long":                 {last: recordedCall("c2"), ran: 2, outage: 20},
		"the results of the last one were refused, and the daemon restarts": {last: recordedCall("c2"), ran: 2, restart: true},
		"the call of the last one was refused for long":                     {last: recordedKind(schema.TurnToolResults), ran: 1, outage: 20},
		"the stop cut the last one short":                                   {last: recordedCall("c2"), ran: 2, stopped: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			r.fillBehind(tc.last)
			ran := 0
			runs, call := r.effectTool(func(ctx context.Context) (any, error) {
				ran++
				if tc.stopped && ran == 2 {
					_ = r.failClosed(errors.New("injected stop"))
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return "done", nil
			})
			r.adapter.Script(toolRound(call("c1")), toolRound(call("c2")))
			r.answers(3)
			acceptStart(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			for range tc.outage {
				r.retry()
				if err := runAcceptedInput(r.Session); !errors.Is(err, ErrTranscriptFailedClosed) {
					t.Fatalf("input on a full disk = %v, want the fail-closed refusal", err)
				}
			}
			if ran != tc.ran {
				t.Fatalf("%d tools ran before the disk was back, want %d", ran, tc.ran)
			}

			var turns []schema.Turn
			if tc.restart {
				r.served.settle(t, r.Session)
				restored := restoreExecutionSessionWith(t, r.stateDir, r.ID(), &agenttest.ExecutionAdapter{})
				if err := runAcceptedInput(restored); err != nil {
					t.Fatal(err)
				}
				messageTurns(t, restored, "work")
				turns = transcriptTurnsOf(t, restored)
			} else {
				r.heal()
				if err := runAcceptedInput(r.Session); err != nil {
					t.Fatalf("the turn did not go on: %v", err)
				}
				turns = r.requireWentOn(t, "work")
			}
			if runs["c1"] != 1 || runs["c2"] != 1 {
				t.Errorf("the tools ran %v times, want once each", runs)
			}
			for _, id := range []string{"c1", "c2"} {
				if at := resultsOf(turns, id); len(at) != 1 {
					t.Fatalf("%d results of %s, want 1", len(at), id)
				}
			}
			if tc.restart || tc.stopped {
				requireToolOutcomes(t, turns, nil, []string{"c2"})
			}
		})
	}
}

// A reply the disk refused is kept for its own turn alone, and only until
// something else decides how that turn goes on: what the person says meanwhile
// reaches the model before any more of its work, a Stop ends the turn, and a
// daemon that restarts asks the model again.
func TestAReplyTheDiskRefusedIsGivenUp(t *testing.T) {
	for name, tc := range map[string]struct {
		meanwhile func(*testing.T, *diskRun)
		restart   bool
		asks      int
	}{
		"for a newer instruction": {asks: 1, meanwhile: func(t *testing.T, r *diskRun) {
			if _, err := r.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: clientMutationInput("steer", nil, nil)}); err != nil {
				t.Fatal(err)
			}
		}},
		"at a Stop": {meanwhile: func(t *testing.T, r *diskRun) {
			if _, err := r.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
				t.Fatal(err)
			}
		}},
		"when the daemon restarts": {asks: 1, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			r.fillBehind(recordedKind(schema.TurnUserInput))
			runs, call := r.effectTool(effectDone)
			r.adapter.Script(toolRound(call("c1")))
			r.answers(3)
			acceptStart(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			if cut := r.failedClosed.cutTurn.Load(); cut == nil || cut.reply.Load() == nil {
				t.Fatal("setup: the turn kept no reply")
			}
			if tc.meanwhile != nil {
				tc.meanwhile(t, r)
			}
			asked := &r.asked
			s := r.Session
			if tc.restart {
				r.served.settle(t, r.Session)
				asked = new(int)
				s = restoreExecutionSessionWith(t, r.stateDir, r.ID(), countingAdapter(asked))
			} else {
				r.heal()
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			if *asked != tc.asks {
				t.Errorf("%d model calls once the disk was back, want %d", *asked, tc.asks)
			}
			if len(runs) != 0 {
				t.Errorf("the tools of the reply ran: %v", runs)
			}
			if cut := s.failedClosed.cutTurn.Load(); cut != nil && cut.reply.Load() != nil {
				t.Error("the reply is still kept")
			}
		})
	}
}

// A Stop ends a turn that waits to go on, whether the disk is back by then or
// not: the turn closes interrupted, once, and the model is not asked for it.
func TestAStopEndsATurnTheDiskCutShort(t *testing.T) {
	for name, healFirst := range map[string]bool{"while the disk refuses entries": false, "when the disk is back": true} {
		for origin, accept := range map[string]func(*testing.T, *Session, string){"started": acceptStart, "queued": acceptQueued} {
			t.Run(name+"/"+origin, func(t *testing.T) {
				r := newDiskRun(t)
				r.fillBehind(recordedKind(schema.TurnUserInput))
				r.answers(3)
				accept(t, r.Session, "work")
				_ = runAcceptedInput(r.Session)
				r.requireStopped(t)
				r.asked = 0
				if healFirst {
					r.heal()
				}
				if _, err := r.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
					t.Fatalf("the Stop was refused: %v", err)
				}
				if !healFirst {
					r.heal()
				}
				if err := runAcceptedInput(r.Session); err != nil {
					t.Fatal(err)
				}
				if r.asked != 0 {
					t.Errorf("%d model calls for a stopped turn", r.asked)
				}
				turns := transcriptTurnsOf(t, r.Session)
				if got := completionsOf(turns, firstInputTurn(t, turns)); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnInterrupted}) {
					t.Errorf("completions of the stopped turn = %v, want one interrupted", got)
				}
				acceptStart(t, r.Session, "next")
				if err := runAcceptedInput(r.Session); err != nil {
					t.Fatalf("the next message did not run: %v", err)
				}
				requireNothingOwed(t, r.Session)
				r.served.settle(t, r.Session)
				if ran := messageTurns(t, r.Session, "next"); len(ran) != 1 {
					t.Errorf("the next message ran as %v, want once", ran)
				}
			})
		}
	}
}

// What the person says while a turn waits for the disk is not lost behind it: a
// steer joins the turn before the model is asked again, and messages run after
// it in the order they were accepted.
func TestInputSentWhileATurnWaitsForTheDiskFollowsIt(t *testing.T) {
	for origin, accept := range map[string]func(*testing.T, *Session, string){"started": acceptStart, "queued": acceptQueued} {
		t.Run(origin, func(t *testing.T) {
			r := newDiskRun(t)
			r.fillBehind(recordedKind(schema.TurnUserInput))
			r.answers(5)
			accept(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			acceptQueued(t, r.Session, "second")
			acceptStart(t, r.Session, "third")
			if _, err := r.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: clientMutationInput("steer", nil, nil)}); err != nil {
				t.Fatal(err)
			}
			r.heal()
			if err := runAcceptedInput(r.Session); err != nil {
				t.Fatal(err)
			}
			requireNothingOwed(t, r.Session)
			r.served.settle(t, r.Session)
			if ran := messageTurns(t, r.Session, "work", "second", "third"); !slices.Equal(ran, []string{"work", "second", "third"}) {
				t.Errorf("the messages ran in the order %v", ran)
			}
			turns := transcriptTurnsOf(t, r.Session)
			work := firstInputTurn(t, turns)
			steer := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.ClientMutationID == "steer" })
			if steer < 0 || turns[steer].TurnID != work {
				t.Fatalf("the steer is entry %d, want it in the turn that waited", steer)
			}
			if !slices.ContainsFunc(turns[steer:], func(turn schema.Turn) bool { return turn.TurnID == work && turn.Kind == schema.TurnAssistant }) {
				t.Error("the model was not asked again once the turn had the steer")
			}
		})
	}
}

// The rounds a turn ran before the disk cut it short count against its budget:
// it gets no more of them than a turn the disk left alone, and ends the same way.
func TestATurnTheDiskCutShortKeepsItsRoundBudget(t *testing.T) {
	const budget = 3
	run := func(t *testing.T, roundsBeforeCut int) (rounds int, ends []schema.TurnCompletionStatus) {
		r := newDiskRun(t)
		r.cfg.MaxToolRoundsPerInput = budget
		results := 0
		r.fillBehind(func(turn schema.Turn) bool {
			if turn.Kind == schema.TurnToolResults {
				results++
			}
			return roundsBeforeCut > 0 && results == roundsBeforeCut
		})
		for i := range 2 * budget {
			r.adapter.Script(toolRound(sayCall("c"+string(rune('a'+i)), "working", schema.CommunicateNextSendAndContinue)))
		}
		acceptStart(t, r.Session, "work")
		_ = runAcceptedInput(r.Session)
		if roundsBeforeCut > 0 {
			r.requireStopped(t)
			r.heal()
			_ = runAcceptedInput(r.Session)
		}
		requireNothingOwed(t, r.Session)
		r.served.settle(t, r.Session)
		turns := transcriptTurnsOf(t, r.Session)
		for _, turn := range turns {
			if turn.Kind == schema.TurnAssistant && len(conversation.AssistantToolCalls(turn.Message)) > 0 {
				rounds++
			}
		}
		return rounds, completionsOf(turns, firstInputTurn(t, turns))
	}
	wantRounds, wantEnds := run(t, 0)
	if wantRounds != budget {
		t.Fatalf("setup: an undisturbed turn ran %d rounds on a budget of %d", wantRounds, budget)
	}
	for _, cut := range []int{1, 2} {
		if rounds, ends := run(t, cut); rounds != wantRounds || !slices.Equal(ends, wantEnds) {
			t.Errorf("cut after %d rounds: %d rounds and completions %v, want %d and %v", cut, rounds, ends, wantRounds, wantEnds)
		}
	}
}

// A goal goes on after the disk cut one of its turns short: the disk is not the
// person, so nothing says they interrupted it and nothing blocks the goal.
func TestAGoalGoesOnAfterTheDiskCutItsTurnShort(t *testing.T) {
	r := newDiskRun(t)
	var kicks atomic.Int32
	r.SetKickFunc(func(string) { kicks.Add(1) })
	r.adapter.Script(
		func(ctx context.Context) (llm.Response, error) {
			if _, err := r.SetGoal(ctx, "finish the task"); err != nil {
				t.Error(err)
			}
			return agenttest.CommunicateResponse(true, "started"), nil
		},
		func(context.Context) (llm.Response, error) {
			r.full.Store(true)
			return agenttest.CommunicateResponse(true, "never recorded"), nil
		},
	)
	_, _ = r.ProcessInput(context.Background(), "work", nil)
	r.requireStopped(t)
	kicks.Store(0)
	r.heal()
	if status, _, _ := r.GoalStatus(); status != string(goal.StatusActive) {
		t.Errorf("the goal is %q once the disk is back, want it active", status)
	}
	if got := kicks.Load(); got != 1 {
		t.Errorf("%d goal continuations once the disk is back, want 1", got)
	}
	r.served.settle(t, r.Session)
	for _, turn := range transcriptTurnsOf(t, r.Session) {
		if turn.SteeringKind == events.SteeringKindInterrupted {
			t.Error("history says the person interrupted the turn")
		}
	}
}

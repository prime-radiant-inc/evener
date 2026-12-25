package agent

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// servedWakes runs what a session is woken for, the way the serve loop does.
type servedWakes struct {
	*Session
	notices atomic.Int32
}

func serveWakesOf(s *Session) *servedWakes {
	w := &servedWakes{Session: s}
	s.SetNotifyFunc(func() { w.notices.Add(1) })
	return w
}

// run runs accepted input and wakes until the session rests or refuses one.
func (w *servedWakes) run(t *testing.T) error {
	t.Helper()
	for range 20 {
		if err := runAcceptedInput(w.Session); err != nil {
			return err
		}
		if w.notices.Swap(0) == 0 {
			return nil
		}
		if _, err := w.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			return err
		}
	}
	t.Fatal("the session goes on waking itself")
	return nil
}

func acceptSteer(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: clientMutationInput(id, nil, nil)}); err != nil {
		t.Fatal(err)
	}
}

// wakes are what begins a turn that no message of a client is named after.
var wakes = map[string]func(*testing.T, *Session){
	"a finished job": func(t *testing.T, s *Session) {
		enqueueCompletedJobNotification(t, s, "job_a")
		s.notify()
	},
	"a watch that ended": func(t *testing.T, s *Session) {
		if !s.enqueueSystemNotification("the watch ended") {
			t.Fatal("setup: the notice was refused")
		}
	},
	"a helper's news": func(t *testing.T, s *Session) {
		const id = "delegate:dlg_worker/delivery/1"
		if _, err := s.appendDelegateNotificationDurably(id, "the helper is done"); err != nil {
			t.Fatal(err)
		}
		if err := s.armDelegateAttention(id); err != nil {
			t.Fatal(err)
		}
	},
	"a steer": func(t *testing.T, s *Session) { acceptSteer(t, s, "steer") },
}

// answerOnAFullDisk is a model call that fills the disk before it answers, so
// that its answer is not recorded.
func (r *diskRun) answerOnAFullDisk(context.Context) (llm.Response, error) {
	r.full.Store(true)
	return agenttest.CommunicateResponse(true, "the answer"), nil
}

// completedTurns names the execution turns that completed, in order.
func completedTurns(turns []schema.Turn) (ids []string) {
	for _, turn := range turns {
		if turn.Kind == schema.TurnCompletion && turn.Completion.Status == schema.TurnCompleted {
			ids = append(ids, turn.TurnID)
		}
	}
	return ids
}

func countTurns(turns []schema.Turn, match func(schema.Turn) bool) (n int) {
	for _, turn := range turns {
		if match(turn) {
			n++
		}
	}
	return n
}

// A turn that a wake began goes on once the disk that cut it short takes entries
// again, also when the daemon restarted meanwhile: what woke the session is
// answered once, without another word from anybody, its tools run once, and the
// model is asked only for what it had not said yet.
func TestATurnAWakeBeganGoesOnAfterTheDiskCutItShort(t *testing.T) {
	for origin, wake := range wakes {
		for cut, tools := range map[string]bool{"its answer was refused": false, "the results of its tool were refused": true} {
			for name, after := range map[string]struct {
				retries int
				restart bool
			}{"a short outage": {}, "a long outage": {retries: 5}, "a restart": {restart: true}} {
				t.Run(origin+"/"+cut+"/"+name, func(t *testing.T) {
					r := newDiskRun(t)
					w := serveWakesOf(r.Session)
					runs, call := r.effectTool(func(context.Context) (any, error) {
						r.full.Store(true)
						return "done", nil
					})
					if tools {
						r.adapter.script(toolRound(call("c1")))
					} else {
						r.adapter.script(r.answerOnAFullDisk)
					}
					r.answers(4)
					wake(t, r.Session)
					_ = w.run(t)
					r.requireStopped(t)
					r.asked = 0
					for range after.retries {
						r.retry()
						if err := w.run(t); r.failedClosedRefusal() == nil {
							t.Fatalf("the stop ended on a full disk: %v", err)
						}
					}
					if r.asked != 0 {
						t.Fatalf("%d model calls on a full disk", r.asked)
					}

					asked, asks := &r.asked, 0
					if after.restart { // the refused answer went with the process
						asks = 1
					}
					if after.restart {
						r.served.settle(r.Session)
						asked = new(int)
						w = serveWakesOf(restoreExecutionSessionWith(t, r.stateDir, r.ID(), countingAdapter(asked)))
					} else {
						r.heal()
					}
					if err := w.run(t); err != nil {
						t.Fatalf("the turn did not go on: %v", err)
					}
					if *asked != asks {
						t.Errorf("%d model calls once the disk was back, want %d", *asked, asks)
					}
					requireNothingOwed(t, w.Session)
					turns := transcriptTurnsOf(t, w.Session)
					if completed := completedTurns(turns); len(completed) != 1 {
						t.Errorf("completed turns = %v, want one", completed)
					}
					if n := countTurns(turns, recordedKind(schema.TurnCommunicate)); n != 1 {
						t.Errorf("history holds %d answers, want 1", n)
					}
					news := func(turn schema.Turn) bool { return turn.Kind == schema.TurnSteering && turn.GoalContinuation == nil }
					if n := countTurns(turns, news); n != 1 && origin != "a helper's news" {
						t.Errorf("history holds what woke the session %d times, want once", n)
					}
					if origin == "a finished job" {
						if n := notificationDeliveredCount(t, w.jobManager, "job_a"); n != 1 {
							t.Errorf("the job's end was delivered %d times, want once", n)
						}
					}
					if tools {
						if runs["c1"] != 1 {
							t.Errorf("the tool ran %d times, want once", runs["c1"])
						}
						// Restore ends the turn of a helper's news, and a turn of its own
						// takes the news again.
						takenAgain := after.restart && origin == "a helper's news"
						if n := len(resultsOf(turns, "c1")); n != 1 && !takenAgain {
							t.Errorf("history holds %d results of the tool, want 1", n)
						}
					}
				})
			}
		}
	}
}

// A daemon that dies in such a turn leaves it to the next one, which finishes it
// once: what woke the session is not recorded again and a tool that ran does not
// run again. Only what a person sent and has no answer yet is a reason to start
// that daemon.
func TestATurnAWakeBeganGoesOnAfterACrash(t *testing.T) {
	for origin, wake := range wakes {
		for cut, tc := range map[string]struct{ behindTool, answered bool }{
			"before the model answered":     {},
			"behind the result of its tool": {behindTool: true},
			"behind its recorded answer":    {answered: true},
		} {
			behindTool := tc.behindTool
			t.Run(origin+"/"+cut, func(t *testing.T) {
				r := newDiskRun(t)
				w := serveWakesOf(r.Session)
				_, call := r.effectTool(effectDone)
				if behindTool {
					r.adapter.script(toolRound(call("c1")))
				}
				image := filepath.Join(t.TempDir(), "crashed")
				if tc.answered {
					r.crashBehind(t, image, recordedKind(schema.TurnCommunicate))
				}
				r.adapter.script(func(context.Context) (llm.Response, error) {
					if !tc.answered {
						copyCrashImage(t, r.stateDir, image)
					}
					return agenttest.CommunicateResponse(true, "the answer"), nil
				})
				wake(t, r.Session)
				if err := w.run(t); err != nil {
					t.Fatalf("setup: %v", err)
				}

				input, starts, err := ReadPersistedUnfinishedInput(t.Context(), image, r.ID())
				if err != nil {
					t.Fatal(err)
				}
				if owed := origin == "a steer" && !tc.answered; starts != owed || slices.Contains(input, "steer") != owed {
					t.Errorf("input of the crashed session = %q, starts it = %t, want that only for a steer without an answer", input, starts)
				}
				asked := 0
				w = serveWakesOf(restoreExecutionSessionWith(t, image, r.ID(), countingAdapter(&asked)))
				if err := w.run(t); err != nil {
					t.Fatalf("the turn did not go on: %v", err)
				}
				asks, done := 1, 1
				switch {
				case tc.answered && origin == "a helper's news":
					done = 2 // the transcript cannot tell whether the answer had read it
				case tc.answered:
					asks = 0
				}
				if asked != asks {
					t.Errorf("%d model calls after the restart, want %d", asked, asks)
				}
				requireNothingOwed(t, w.Session)
				turns := transcriptTurnsOf(t, w.Session)
				if completed := completedTurns(turns); len(completed) != done {
					t.Errorf("completed turns = %v, want %d", completed, done)
				}
				if origin == "a helper's news" {
					return // it is owed until a turn that answered it has ended, so a new turn takes it
				}
				if n := countTurns(turns, recordedKind(schema.TurnSteering)); n != 1 {
					t.Errorf("history holds what woke the session %d times, want once", n)
				}
				if behindTool {
					if results := resultsOf(turns, "c1"); len(results) != 1 {
						t.Errorf("history holds %d results of the tool, want 1", len(results))
					}
				}
			})
		}
	}
}

// The hub ends its tries when daemon after daemon dies with the same input
// unfinished. A turn that a steer began is such input as often as it kills its
// daemon, and no longer once it has ended, also beside a message that waits.
func TestASteersTurnIsTheSameUnfinishedInputAtEveryCrash(t *testing.T) {
	r := newDiskRun(t)
	images := t.TempDir()
	image := func(name string, n int) string { return filepath.Join(images, name+strconv.Itoa(n)) }
	leave := func(dir, image string) func(context.Context) (llm.Response, error) {
		return func(context.Context) (llm.Response, error) {
			copyCrashImage(t, dir, image)
			return agenttest.CommunicateResponse(true, "the answer"), nil
		}
	}
	requireUnfinished := func(dir string, want ...string) {
		t.Helper()
		input, runs, err := ReadPersistedUnfinishedInput(t.Context(), dir, r.ID())
		if err != nil || !runs || !slices.Equal(input, want) {
			t.Errorf("unfinished input = %q, runs = %t, err = %v, want %q to run", input, runs, err, want)
		}
	}

	r.adapter.script(func(ctx context.Context) (llm.Response, error) {
		acceptQueued(t, r.Session, "waiting")
		return leave(r.stateDir, image("cut", 0))(ctx)
	})
	r.answers(1)
	acceptSteer(t, r.Session, "steer")
	w := serveWakesOf(r.Session)
	if err := w.run(t); err != nil {
		t.Fatalf("setup: %v", err)
	}
	const crashes = 3
	for n := range crashes {
		dir := image("cut", n)
		requireUnfinished(dir, "steer", "waiting")
		adapter := &executionAdapter{}
		adapter.script(leave(dir, image("cut", n+1)), leave(dir, image("ended", n)))
		w = serveWakesOf(restoreExecutionSessionWith(t, dir, r.ID(), adapter))
		if err := w.run(t); err != nil {
			t.Fatalf("after crash %d the turn did not go on: %v", n+1, err)
		}
		requireUnfinished(image("ended", n), "waiting")
	}
	requireNothingOwed(t, w.Session)
	turns := transcriptTurnsOf(t, w.Session)
	if n := countTurns(turns, recordedKind(schema.TurnSteering)); n != 1 {
		t.Errorf("history holds the steer %d times, want once", n)
	}
	if completed := completedTurns(turns); len(completed) != 2 {
		t.Errorf("completed turns = %v, want the steer's and the message's", completed)
	}
}

// A full disk can cut the same turn short more than once. It goes on each time,
// and is still one turn.
func TestATurnAWakeBeganGoesOnAfterEveryCut(t *testing.T) {
	r := newDiskRun(t)
	w := serveWakesOf(r.Session)
	_, call := r.effectTool(func(context.Context) (any, error) {
		r.full.Store(true)
		return "done", nil
	})
	r.adapter.script(toolRound(call("c1")), toolRound(call("c2")), toolRound(call("c3")), r.answerOnAFullDisk)
	r.answers(3)
	wakes["a finished job"](t, r.Session)
	for range 3 {
		_ = w.run(t)
		r.requireStopped(t)
		r.heal()
	}
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	if r.asked != 0 {
		t.Errorf("%d model calls beyond the scripted ones", r.asked)
	}
	requireNothingOwed(t, r.Session)
	turns := transcriptTurnsOf(t, r.Session)
	completed := completedTurns(turns)
	if len(completed) != 1 {
		t.Fatalf("completed turns = %v, want one", completed)
	}
	if n := countTurns(turns, func(turn schema.Turn) bool { return turn.Kind == schema.TurnReopen && turn.TurnID == completed[0] }); n != 3 {
		t.Errorf("the turn was reopened %d times, want 3", n)
	}
}

// What the person says while such a turn waits runs behind it, in the order it
// was accepted, and a steer joins the turn before the model is asked again.
func TestInputSentWhileAWokenTurnWaitsFollowsIt(t *testing.T) {
	for name, restart := range map[string]bool{"the disk comes back": false, "the daemon restarts": true} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			w := serveWakesOf(r.Session)
			r.adapter.script(r.answerOnAFullDisk)
			r.answers(4)
			wakes["a finished job"](t, r.Session)
			_ = w.run(t)
			r.requireStopped(t)
			acceptQueued(t, r.Session, "second")
			acceptStart(t, r.Session, "third")
			acceptSteer(t, r.Session, "steer")
			if restart {
				r.served.settle(r.Session)
				w = serveWakesOf(restoreExecutionSessionWith(t, r.stateDir, r.ID(), countingAdapter(new(int))))
			} else {
				r.heal()
			}
			if err := w.run(t); err != nil {
				t.Fatal(err)
			}
			requireNothingOwed(t, w.Session)
			if ran := messageTurns(t, w.Session, "second", "third"); !slices.Equal(ran, []string{"second", "third"}) {
				t.Errorf("the messages ran in the order %v", ran)
			}
			turns := transcriptTurnsOf(t, w.Session)
			notice := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.SteeringKind == events.SteeringKindNotification })
			steer := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.ClientMutationID == "steer" })
			if notice < 0 || steer < 0 || turns[steer].TurnID != turns[notice].TurnID {
				t.Fatalf("the notice is entry %d and the steer entry %d, want both in one turn", notice, steer)
			}
			if completed := completedTurns(turns); len(completed) != 3 || completed[0] != turns[notice].TurnID {
				t.Errorf("turns completed in the order %v, want the notice's turn %s before the two messages", completed, turns[notice].TurnID)
			}
			if !slices.ContainsFunc(turns[steer:], func(turn schema.Turn) bool {
				return turn.TurnID == turns[notice].TurnID && turn.Kind == schema.TurnAssistant
			}) {
				t.Error("the model was not asked again once the turn had the steer")
			}
		})
	}
}

// A Stop ends such a turn while it waits: it closes interrupted, once, the model
// is not asked for it, no daemon is started for it, and the next message runs.
func TestAStopEndsAWokenTurnThatWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		origin             string
		healFirst, restart bool
	}{
		"a notice's, while the disk refuses entries": {origin: "a finished job"},
		"a notice's, when the disk is back":          {origin: "a finished job", healFirst: true},
		"a notice's, before the daemon restarts":     {origin: "a finished job", restart: true},
		"a steer's, when the disk is back":           {origin: "a steer", healFirst: true},
		"a steer's, before the daemon restarts":      {origin: "a steer", restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			w := serveWakesOf(r.Session)
			r.adapter.script(r.answerOnAFullDisk)
			r.answers(4)
			wakes[tc.origin](t, r.Session)
			_ = w.run(t)
			r.requireStopped(t)
			if tc.healFirst {
				r.heal()
			}
			r.asked = 0
			if _, err := r.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
				t.Fatalf("the Stop was refused: %v", err)
			}
			asked := &r.asked
			if tc.restart {
				if input, starts, err := ReadPersistedUnfinishedInput(t.Context(), r.stateDir, r.ID()); err != nil || starts {
					t.Errorf("a daemon starts for the stopped turn, input %q, err %v", input, err)
				}
				r.served.settle(r.Session)
				asked = new(int)
				w = serveWakesOf(restoreExecutionSessionWith(t, r.stateDir, r.ID(), countingAdapter(asked)))
			} else if !tc.healFirst {
				r.heal()
			}
			if err := w.run(t); err != nil {
				t.Fatal(err)
			}
			if *asked != 0 {
				t.Errorf("%d model calls for a stopped turn", *asked)
			}
			turns := transcriptTurnsOf(t, w.Session)
			news := slices.IndexFunc(turns, recordedKind(schema.TurnSteering))
			if got := completionsOf(turns, turns[news].TurnID); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnInterrupted}) {
				t.Errorf("completions of the stopped turn = %v, want one interrupted", got)
			}
			acceptStart(t, w.Session, "next")
			if err := w.run(t); err != nil {
				t.Fatalf("the next message did not run: %v", err)
			}
			requireNothingOwed(t, w.Session)
			if ran := messageTurns(t, w.Session, "next"); len(ran) != 1 {
				t.Errorf("the next message ran as %v, want once", ran)
			}
		})
	}
}

// A turn that asked the person a question as the disk cut it short does not wait
// behind that question: it goes on, and the person's answer reaches the model.
func TestAWokenTurnThatWaitsIsNotHeldByItsOwnQuestion(t *testing.T) {
	r := newDiskRun(t)
	w := serveWakesOf(r.Session)
	r.fillBehind(recordedCall("ask1"))
	r.adapter.script(toolRound(askUserCall("ask1", askUserArgsValid())))
	r.answers(4)
	wakes["a finished job"](t, r.Session)
	_ = w.run(t)
	r.requireStopped(t)
	r.heal()
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	acceptStart(t, r.Session, "my answer")
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	requireNothingOwed(t, r.Session)
	if ran := messageTurns(t, r.Session, "my answer"); len(ran) != 1 {
		t.Errorf("the answer ran as %v, want once", ran)
	}
}

// A conversation copied from one whose woken turn waits leaves that turn to it.
func TestACopiedConversationDoesNotGoOnWithAWokenTurn(t *testing.T) {
	r := newDiskRun(t)
	w := serveWakesOf(r.Session)
	r.adapter.script(r.answerOnAFullDisk)
	r.answers(1)
	wakes["a finished job"](t, r.Session)
	_ = w.run(t)
	r.requireStopped(t)
	r.served.settle(r.Session)
	childID, err := AsideSession(r.stateDir, r.ID())
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	child := serveWakesOf(restoreExecutionSessionWith(t, r.stateDir, childID, countingAdapter(&asked)))
	if err := child.run(t); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Errorf("the copy asked the model %d times by itself", asked)
	}
	requireNothingOwed(t, child.Session)
}

// crashBehind leaves in image what a process killed right behind the first entry
// matching last leaves.
func (r *diskRun) crashBehind(t *testing.T, image string, last func(schema.Turn) bool) {
	taken := false
	r.SetTranscriptRecordedFunc(func(rec transcript.Record) {
		if !taken && last(rec.Turn) {
			taken = true
			copyCrashImage(t, r.stateDir, image)
		}
	})
}

// The turn of a person's steer is that person's input whatever wake it goes on
// with, so a reply in plain text answers it.
func TestAPlainReplyAnswersASteerWhoseTurnWaited(t *testing.T) {
	for name, restart := range map[string]bool{"the disk comes back": false, "the daemon restarts": true} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			w := serveWakesOf(r.Session)
			asked := 0
			plain := func(context.Context) (llm.Response, error) {
				asked++
				return bareTextResponse("the answer", llm.FinishReasonStop), nil
			}
			answers := slices.Repeat([]func(context.Context) (llm.Response, error){plain}, 4)
			r.adapter.script(func(ctx context.Context) (llm.Response, error) {
				r.full.Store(true)
				return plain(ctx)
			})
			r.adapter.script(answers[1:]...)
			acceptSteer(t, r.Session, "steer")
			_ = w.run(t)
			r.requireStopped(t)
			if restart { // the refused reply goes with the process
				asked = 0
				r.served.settle(r.Session)
				adapter := &executionAdapter{}
				adapter.script(answers...)
				w = serveWakesOf(restoreExecutionSessionWith(t, r.stateDir, r.ID(), adapter))
			} else {
				r.heal()
			}
			if err := w.run(t); err != nil {
				t.Fatal(err)
			}
			if asked != 1 {
				t.Errorf("the model was asked %d times, want once", asked)
			}
			requireNothingOwed(t, w.Session)
			turns := transcriptTurnsOf(t, w.Session)
			if n := countTurns(turns, recordedKind(schema.TurnAssistant)); n != 1 {
				t.Errorf("history holds %d replies, want 1", n)
			}
			if n := countTurns(turns, func(turn schema.Turn) bool { return turn.AcceptedReply }); n != 1 {
				t.Errorf("%d replies were accepted as the answer, want 1", n)
			}
			if completed := completedTurns(turns); len(completed) != 1 {
				t.Errorf("completed turns = %v, want one", completed)
			}
		})
	}
}

// A notice's turn runs ahead of every message, so one that ends its daemon each
// time is given up: its news stays in history and the message that waits runs. A
// turn that gets on in between is not.
func TestANoticesTurnThatEndsEveryDaemonLetsTheNextMessageRun(t *testing.T) {
	for name, getsOn := range map[string]bool{"at the same place": false, "each a round further": true} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			images := t.TempDir()
			image := func(n int) string { return filepath.Join(images, strconv.Itoa(n)) }
			die := func(s *Session, adapter *executionAdapter, n int) {
				if getsOn {
					_, call := (&diskRun{Session: s}).effectTool(effectDone)
					adapter.script(toolRound(call("c" + strconv.Itoa(n))))
				}
				adapter.script(func(context.Context) (llm.Response, error) {
					copyCrashImage(t, s.stateDir, image(n))
					return agenttest.CommunicateResponse(true, "the answer"), nil
				})
			}
			die(r.Session, r.adapter, 0)
			wakes["a finished job"](t, r.Session)
			if err := serveWakesOf(r.Session).run(t); err != nil {
				t.Fatalf("setup: %v", err)
			}
			const reruns = 3
			for n := range reruns {
				adapter := &executionAdapter{}
				s := restoreExecutionSessionWith(t, image(n), r.ID(), adapter)
				die(s, adapter, n+1)
				if err := serveWakesOf(s).run(t); err != nil {
					t.Fatalf("after crash %d the turn did not go on: %v", n+1, err)
				}
			}

			asked := 0
			w := serveWakesOf(restoreExecutionSessionWith(t, image(reruns), r.ID(), countingAdapter(&asked)))
			acceptStart(t, w.Session, "waiting")
			if err := w.run(t); err != nil {
				t.Fatal(err)
			}
			requireNothingOwed(t, w.Session)
			if ran := messageTurns(t, w.Session, "waiting"); len(ran) != 1 {
				t.Errorf("the waiting message ran as %v, want once", ran)
			}
			turns := transcriptTurnsOf(t, w.Session)
			want, asks := schema.TurnInterrupted, 1
			if getsOn {
				want, asks = schema.TurnCompleted, 2
			}
			notice := slices.IndexFunc(turns, recordedKind(schema.TurnSteering))
			if got := completionsOf(turns, turns[notice].TurnID); !slices.Equal(got, []schema.TurnCompletionStatus{want}) {
				t.Errorf("completions of the notice's turn = %v, want one %s", got, want)
			}
			if asked != asks {
				t.Errorf("%d model calls in the last daemon, want %d", asked, asks)
			}
		})
	}
}

// The continuation of a goal that was cleared or replaced while the disk kept it
// waiting is over: the model hears nothing of that goal any more.
func TestAWaitingGoalTurnEndsWithItsGoal(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Session) error
		kicked bool
	}{
		"cleared":  {change: (*Session).ClearGoal},
		"replaced": {change: func(s *Session) error { _, err := s.SetGoal(context.Background(), "another task"); return err }, kicked: true},
	} {
		for when, healed := range map[string]bool{"while the disk is full": false, "once the disk is back": true} {
			t.Run(name+" "+when, func(t *testing.T) {
				r := newDiskRun(t)
				w := serveWakesOf(r.Session)
				var kicks atomic.Int32
				r.SetKickFunc(func(string) { kicks.Add(1) })
				r.adapter.script(func(ctx context.Context) (llm.Response, error) {
					if _, err := r.SetGoal(ctx, "finish the task"); err != nil {
						t.Error(err)
					}
					return agenttest.CommunicateResponse(true, "started"), nil
				}, r.answerOnAFullDisk)
				r.answers(3)
				_, _ = r.ProcessInput(context.Background(), "work", nil)
				r.requireStopped(t)
				if healed {
					r.heal()
				}
				if err := tc.change(r.Session); err != nil {
					t.Fatal(err)
				}
				if !healed {
					r.heal()
				}
				if err := w.run(t); err != nil {
					t.Fatal(err)
				}
				if r.asked != 0 {
					t.Errorf("%d model calls for a goal that is gone", r.asked)
				}
				if got := kicks.Load() > 0; got != tc.kicked {
					t.Errorf("the goal engine started a turn = %t, want %t", got, tc.kicked)
				}
				requireNothingOwed(t, r.Session)
				turns := transcriptTurnsOf(t, r.Session)
				goalTurn := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.GoalContinuation != nil })
				if got := completionsOf(turns, turns[goalTurn].TurnID); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnInterrupted}) {
					t.Errorf("completions of the goal's turn = %v, want one interrupted", got)
				}
			})
		}
	}
}

// The wake of a turn that waits is refused while the session is being retired.
// The session wakes itself again when it stays.
func TestAWaitingTurnIsWokenWhenTheSessionStaysResident(t *testing.T) {
	r := newDiskRun(t)
	w := serveWakesOf(r.Session)
	r.adapter.script(r.answerOnAFullDisk)
	r.answers(1)
	wakes["a finished job"](t, r.Session)
	_ = w.run(t)
	r.requireStopped(t)
	r.heal()
	controller, err := NewRetirementController(time.Hour, r.clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(r.Session); err != nil {
		t.Fatal(err)
	}
	settleRetirement(controller)
	w.notices.Store(0)
	if claim, _, err := controller.TryManualClaim(context.Background()); claim != nil || err != nil {
		t.Fatalf("setup: a session with a waiting turn was retired: claim %v, err %v", claim, err)
	}
	if w.notices.Load() == 0 {
		t.Fatal("nothing wakes the session for the turn that waits")
	}
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	requireNothingOwed(t, r.Session)
	if completed := completedTurns(transcriptTurnsOf(t, r.Session)); len(completed) != 1 {
		t.Errorf("completed turns = %v, want one", completed)
	}
}

// A woken turn whose last round ended it, with a question for the person or
// without a word, is over when the daemon dies before the turn is closed.
func TestAWokenTurnThatWasOverDoesNotGoOnAfterACrash(t *testing.T) {
	for name, tc := range map[string]struct {
		round func(context.Context) (llm.Response, error)
		state SessionState
	}{
		"it asked a question": {round: toolRound(askUserCall("ask1", askUserArgsValid())), state: SessionAwaiting},
		"it ended quietly": {round: func(context.Context) (llm.Response, error) {
			return quietYieldResponse("quiet", `{"content":"nothing to do","next":"log_quietly_and_end_turn"}`), nil
		}, state: SessionIdle},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			image := filepath.Join(t.TempDir(), "crashed")
			r.crashBehind(t, image, recordedKind(schema.TurnToolResults))
			r.adapter.script(tc.round)
			wakes["a finished job"](t, r.Session)
			if err := serveWakesOf(r.Session).run(t); err != nil {
				t.Fatalf("setup: %v", err)
			}
			asked := 0
			w := serveWakesOf(restoreExecutionSessionWith(t, image, r.ID(), countingAdapter(&asked)))
			if err := w.run(t); err != nil {
				t.Fatal(err)
			}
			if asked != 0 {
				t.Errorf("%d model calls for a turn that was over", asked)
			}
			if got := w.WireState(); got != string(tc.state) {
				t.Errorf("the session reads %q, want %q", got, tc.state)
			}
			requireNothingOwed(t, w.Session)
		})
	}
}

// A daemon that its supervisor stops leaves such a turn to the next one, as a
// daemon that died does.
func TestATurnAWakeBeganGoesOnAfterAnOrderlyShutdown(t *testing.T) {
	r := newDiskRun(t)
	signalCtx, stop := context.WithCancel(context.Background())
	defer stop()
	r.adapter.script(func(ctx context.Context) (llm.Response, error) {
		stop()
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	})
	wakes["a finished job"](t, r.Session)
	if _, err := r.ProcessInputKind(WithSignalShutdown(signalCtx, signalCtx), "", nil, EntryNotification); err == nil {
		t.Fatal("setup: the shutdown did not cut the turn short")
	}
	r.served.settle(r.Session)
	asked := 0
	w := serveWakesOf(restoreExecutionSessionWith(t, r.stateDir, r.ID(), countingAdapter(&asked)))
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	if asked != 1 {
		t.Errorf("%d model calls after the restart, want 1", asked)
	}
	requireNothingOwed(t, w.Session)
	turns := transcriptTurnsOf(t, w.Session)
	notice := slices.IndexFunc(turns, recordedKind(schema.TurnSteering))
	if got := completionsOf(turns, turns[notice].TurnID); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnCompleted}) {
		t.Errorf("completions of the turn = %v, want one completed", got)
	}
}

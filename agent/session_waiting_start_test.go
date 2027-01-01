package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A root that waits must be woken by the work it waits on and order what it
// runs next. A root that yields with communicate({}) while a delegate still
// runs sleeps idle with the delegate blocked, and the delegate's report wakes
// it into a turn that presents the report to the model. A person's message goes
// ahead of everything the session would do next on its own once the turn that
// runs has ended, steering left behind rides in that start's turn, cancelling a
// queued message ahead of a start wakes the start, and a session with no serve
// loop keeps a dead daemon's start accepted without holding anything else up.

const waitingStartObjective = "objective-of-the-active-goal"

// recordTurns scripts a model that ends every turn at once. It records what
// opened each one -- the message, "notice" or "goal" -- and then calls during,
// if set, with that name while the turn runs.
func recordTurns(sess **Session, opened *[]string, during func(turn string)) []func(llm.Request) llm.Response {
	return slices.Repeat([]func(llm.Request) llm.Response{func(req llm.Request) llm.Response {
		turn := lastTextMessage(req)
		switch {
		case lastMessageIsNotification(req):
			turn = "notice"
		case strings.Contains(turn, waitingStartObjective):
			turn = "goal"
			_ = (*sess).ClearGoal() // One continuation is enough.
		}
		*opened = append(*opened, turn)
		if during != nil {
			during(turn)
		}
		return agenttest.FinalResponse("done")
	}}, 8)
}

// A root that yields with communicate({}) while a delegate still runs sleeps idle with
// the delegate blocked, and the delegate's report wakes it into a turn that
// presents the report to the model. This is the contract the prompt's wait
// line promises: ending the turn on a running delegate loses nothing, because
// the report comes back.
//
// The child is held on reportGate until the root is provably idle, so the
// wake the test observes can only come from a report that arrived AFTER the
// wait; a child that answered during the first turn would prove nothing.
func TestWaitingRootIsWokenByItsDelegateReport(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("WAITED-CHILD")
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("del_wait", "WAITED-CHILD: report the answer.")
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("wait-for-child", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "CHILD-ANSWER") {
				return communicateWithDefaultOutput("woke without the child's report")
			}
			return communicateWithDefaultOutput("got the answer")
		},
	)
	reportGate := make(chan struct{})
	releaseReport := sync.OnceFunc(func() { close(reportGate) })
	t.Cleanup(releaseReport)
	adapter.script("WAITED-CHILD", func(llm.Request) llm.Response {
		<-reportGate
		return communicateWithDefaultOutput("CHILD-ANSWER")
	})
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) { cfg.NonInteractive = false })
	wakes := make(chan struct{}, 8)
	root.SetNotifyFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), stallHandshakeTimeout)
	defer cancel()
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requireQuietToolResult(t, root, "wait-for-child")

	// The root accepted the waiting turn end and rested: it is idle, it asks
	// nobody for attention, and the child has not answered yet.
	if got := root.State(); got != SessionIdle {
		t.Fatalf("root state after a waiting turn end = %q, want %q: a wait asks nobody for attention", got, SessionIdle)
	}
	if len(rootPendingAttention(root)) != 0 {
		t.Fatal("the child's report reached the root before the wait settled: the wake would not prove causality")
	}
	// Delegate creation launches the child in its own goroutine, so the root
	// finishing its turn says nothing about the child having reached the
	// provider yet. Wait for that request, then assert it is still the only
	// one: the child is parked on reportGate, not answering.
	if got := len(adapter.waitForRequests(t, "WAITED-CHILD", 1)); got != 1 {
		t.Fatalf("child requests = %d, want the single blocked request only", got)
	}

	// Release the child. Its report raises the wake a served root listens on.
	releaseReport()
	select {
	case <-wakes:
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("the child's report did not wake the waiting root: a wait would have stranded the result")
	}
	testwait.Until(t, "the child's report attention to arm", func() bool {
		return len(rootAttentionFold(t, root).PendingIDs()) > 0
	})

	// The wake starts the root's turn, which presents the report to the model.
	if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("root notification turn: %v", err)
	}
	requests := adapter.requestsFor("root")
	if len(requests) == 0 {
		t.Fatal("the root made no model request")
	}
	if !requestContainsText(requests[len(requests)-1], "CHILD-ANSWER") {
		t.Fatal("the root's notification turn did not present the child's report")
	}

	// The reported answer, not the wait line, is the root's latest turn end.
	reply, reported := root.communicatedReply()
	if !reported {
		t.Fatal("the root accepted no turn-ending communicate")
	}
	var envelope struct{ Message string }
	if err := json.Unmarshal([]byte(reply), &envelope); err != nil {
		t.Fatalf("root's reply is not the canonical output envelope (%v): %q", err, reply)
	}
	if got := strings.TrimSpace(envelope.Message); got != "got the answer" {
		t.Fatalf("root's last report = %q, want the answer its wake produced", got)
	}
}

// A person's message goes ahead of everything the session would do next on its
// own once the turn that runs has ended.
func TestAWaitingStartRunsBeforeTheSessionsOwnWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		goal   bool
		during func(t *testing.T, sess *Session, turn string)
		want   []string
	}{
		"a job notice": {
			during: func(t *testing.T, sess *Session, turn string) {
				if turn == "running" {
					enqueueCompletedJobNotification(t, sess, "finished-job")
					startMutation(t, sess, "start")
				}
			},
			want: []string{"running", "start", "notice"},
		},
		"a goal continuation put off for a job notice": {
			goal: true,
			during: func(t *testing.T, sess *Session, turn string) {
				switch turn {
				case "running":
					enqueueCompletedJobNotification(t, sess, "finished-job")
				case "notice":
					startMutation(t, sess, "start")
				}
			},
			want: []string{"running", "notice", "start", "goal"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var sess *Session
			var opened []string
			sess = newSession(t, withConfig(SessionConfig{}), withSteps(recordTurns(&sess, &opened, func(turn string) { tc.during(t, sess, turn) })...))
			sess.SetClientMutationStartWakeFunc(func() {})
			if tc.goal {
				sess.getOrCreateGoalStore().Set(waitingStartObjective, time.Now())
			}
			startMutation(t, sess, "running")

			runServeProbes(t, sess)
			if !slices.Equal(opened, tc.want) {
				t.Fatalf("turns ran as %q, want %q", opened, tc.want)
			}
		})
	}
}

// Steering a turn left behind rides in the turn of a start accepted before it.
func TestSteeringLeftBehindAWaitingStartRidesInItsTurn(t *testing.T) {
	t.Parallel()
	var sess *Session
	sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
		startMutation(t, sess, "start")
		steerMutation(t, sess, "steer")
		return agenttest.FinalResponse("done")
	})
	startMutation(t, sess, "running")

	runServeProbes(t, sess)
	turnOf := map[string]string{}
	for _, entry := range transcriptTurnsOf(t, sess) {
		if entry.Kind == schema.TurnUserInput || entry.Kind == schema.TurnSteering && entry.ClientMutationID != "" {
			turnOf[entry.Message.Text()] = entry.TurnID
		}
	}
	if turnOf["steer"] == "" || turnOf["steer"] != turnOf["start"] {
		t.Fatalf("messages ran in the turns %q, want the steer in the start's", turnOf)
	}
}

// The serve loop asks for a start and then for queued input. A message that is
// cancelled between the two leaves both empty-handed, so the cancel sends the
// loop round again.
func TestCancellingTheMessageAheadOfAStartWakesTheStart(t *testing.T) {
	t.Parallel()
	sess := newOrderTestSession(t, t.TempDir(), nil)
	queueOneMutation(t, sess, "cm-ahead", "ahead")
	startMutation(t, sess, "start")
	wakes := 0
	sess.SetClientMutationStartWakeFunc(func() { wakes++ })
	if wakes != 0 {
		t.Fatalf("a start behind a queued message woke the loop %d times", wakes)
	}
	if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if wakes != 1 {
		t.Fatalf("the cancel woke the start %d times, want once", wakes)
	}
}

// A session no serve loop drives runs no start. One that a dead daemon left
// waits for the next daemon and keeps nothing else from running.
func TestAStartHoldsNothingUpWithoutAServeLoop(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		goal   bool
		queued bool
		during func(t *testing.T, sess *Session, turn string)
		want   []string
	}{
		"a goal":           {goal: true, want: []string{"go", "goal"}},
		"a queued message": {queued: true, want: []string{"go", "behind"}},
		"a steer the turn did not take": {
			queued: true,
			during: func(t *testing.T, sess *Session, turn string) {
				if turn == "behind" {
					steerMutation(t, sess, "steer")
				}
			},
			want: []string{"go", "behind", "steer"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			crashed := newOrderTestSession(t, dir, nil)
			startMutation(t, crashed, "left")
			if tc.queued {
				queueOneMutation(t, crashed, "cm-behind", "behind")
			}
			crashed.Close()

			meta, err := schema.LoadSessionMeta(dir, crashed.ID())
			if err != nil {
				t.Fatalf("load the session: %v", err)
			}
			var restored *Session
			var opened []string
			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", recordTurns(&restored, &opened, func(turn string) {
				if tc.during != nil {
					tc.during(t, restored, turn)
				}
			})...))
			restored, err = RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
				RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
			if err != nil {
				t.Fatalf("restore the session: %v", err)
			}
			t.Cleanup(restored.Close)
			if tc.goal {
				restored.getOrCreateGoalStore().Set(waitingStartObjective, time.Now())
			}

			if _, err := restored.ProcessInput(tripwireCtx(t), "go", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if !slices.Equal(opened, tc.want) {
				t.Fatalf("turns ran as %q, want %q", opened, tc.want)
			}
			if left := restored.clientMutations.Snapshot().PendingExecutions["cm-left"]; left.ExecutionState != "accepted" {
				t.Fatalf("the start is %q, want it still accepted", left.ExecutionState)
			}
		})
	}
}

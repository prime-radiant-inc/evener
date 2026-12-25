package agent

import (
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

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
			if left := restored.clientMutations.snapshot().PendingExecutions["cm-left"]; left.ExecutionState != "accepted" {
				t.Fatalf("the start is %q, want it still accepted", left.ExecutionState)
			}
		})
	}
}

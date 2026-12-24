package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// runServeProbes asks for accepted work the way the serve loop does before it
// waits for a wake, the start path first, until neither path has any.
func runServeProbes(t *testing.T, sess *Session) {
	t.Helper()
	ctx := tripwireCtx(t)
	for {
		_, ran, err := sess.ProcessClientMutationStart(ctx, nil)
		if err == nil && !ran {
			_, ran, err = sess.ProcessPendingUserInput(ctx, nil)
		}
		if err != nil {
			t.Fatalf("run accepted input: %v", err)
		}
		if !ran {
			return
		}
	}
}

// answers scripts a model that gives first to its first request, if set, and
// ends every other turn at once.
func answers(first func(llm.Request) llm.Response) []func(llm.Request) llm.Response {
	done := func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }
	steps := slices.Repeat([]func(llm.Request) llm.Response{done}, 8)
	if first != nil {
		steps[0] = first
	}
	return steps
}

func newOrderTestSession(t *testing.T, dir string, first func(llm.Request) llm.Response) *Session {
	t.Helper()
	return newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}), withSteps(answers(first)...))
}

func startMutation(t *testing.T, sess *Session, text string) {
	t.Helper()
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-" + text,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}); err != nil {
		t.Fatalf("turn/start %q: %v", text, err)
	}
}

func assertRanInOrder(t *testing.T, sess *Session, want ...string) {
	t.Helper()
	var ran []string
	for _, turn := range sess.hydrateResidentTurns(func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput }) {
		ran = append(ran, turn.Message.Text())
	}
	if !slices.Equal(ran, want) {
		t.Fatalf("messages ran in the order %q, want the order they were accepted in %q", ran, want)
	}
	if snapshot := sess.clientMutations.snapshot(); snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) != 0 || len(snapshot.PendingExecutions) != 0 {
		t.Fatalf("accepted input is left over: active=%q queue=%d pending=%d", snapshot.ActiveTurnID, len(snapshot.InputQueue), len(snapshot.PendingExecutions))
	}
}

func TestAcceptedMessagesRunInTheOrderTheyWereAccepted(t *testing.T) {
	t.Parallel()

	t.Run("a start behind the turn a dead daemon left", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "running")
		if _, err := crashed.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		queueOneMutation(t, crashed, "cm-before", "before")
		crashed.Close()

		meta, err := schema.LoadSessionMeta(dir, crashed.ID())
		if err != nil {
			t.Fatalf("load the session: %v", err)
		}
		var restored *Session
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", answers(func(llm.Request) llm.Response {
			startMutation(t, restored, "start")
			queueOneMutation(t, restored, "cm-after", "after")
			queueOneMutation(t, restored, "cm-last", "last")
			return agenttest.FinalResponse("done")
		})...))
		restored, err = RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
			RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
		if err != nil {
			t.Fatalf("restore the session: %v", err)
		}
		t.Cleanup(restored.Close)

		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "running", "before", "start", "after", "last")
	})

	t.Run("a start beside a turn the daemon began on its own", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		enqueueCompletedJobNotification(t, sess, "finished-job")
		startMutation(t, sess, "start")

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("run the notification: %v", err)
		}
		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "start", "after")
	})

	t.Run("an answer given while the turn that asked is ending", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
		})
		asked := false
		sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
			if asked {
				return
			}
			asked = true
			startMutation(t, s, "answer")
			queueOneMutation(t, s, "cm-after", "after")
		}
		startMutation(t, sess, "asks")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "asks", "answer", "after")
	})

	t.Run("a start behind a message still in the queue", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		queueOneMutation(t, sess, "cm-before", "before")
		startMutation(t, sess, "start")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "before", "start")
	})

	// A Stop parked the queue, so the message that lets it go runs ahead of it.
	t.Run("a start that releases a parked queue", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		queueOneMutation(t, sess, "cm-parked", "parked")
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		startMutation(t, sess, "start")
		queueOneMutation(t, sess, "cm-after", "after")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "start", "parked", "after")
	})
}

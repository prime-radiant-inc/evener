package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// runServeProbes asks for accepted work the way the serve loop does before it
// waits for a wake, the start path first, until neither path has any.
func runServeProbes(t *testing.T, sess *Session) {
	t.Helper()
	sess.SetClientMutationStartWakeFunc(func() {})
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
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}), withSteps(answers(first)...))
	sess.SetClientMutationStartWakeFunc(func() {})
	return sess
}

// restoreOrderTestSession opens the session a dead daemon left in dir.
func restoreOrderTestSession(t *testing.T, dir, id string, first func(llm.Request) llm.Response) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("load the session: %v", err)
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", answers(first)...))
	restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
		RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("restore the session: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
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

		var restored *Session
		restored = restoreOrderTestSession(t, dir, crashed.ID(), func(llm.Request) llm.Response {
			startMutation(t, restored, "start")
			queueOneMutation(t, restored, "cm-after", "after")
			queueOneMutation(t, restored, "cm-last", "last")
			return agenttest.FinalResponse("done")
		})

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

func steerMutation(t *testing.T, sess *Session, text string) {
	t.Helper()
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-" + text,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}); err != nil {
		t.Fatalf("turn/steer %q: %v", text, err)
	}
}

// messagesByTurn is what reached the model from outside, in the order the
// transcript recorded it and grouped by the turn that took it.
func messagesByTurn(t *testing.T, sess *Session) [][]schema.Turn {
	t.Helper()
	var turns [][]schema.Turn
	for _, entry := range transcriptTurnsOf(t, sess) {
		if entry.Kind != schema.TurnUserInput && (entry.Kind != schema.TurnSteering || entry.ClientMutationID == "") {
			continue
		}
		if last := len(turns) - 1; last >= 0 && turns[last][0].TurnID == entry.TurnID {
			turns[last] = append(turns[last], entry)
		} else {
			turns = append(turns, []schema.Turn{entry})
		}
	}
	return turns
}

// assertTurnsSaid checks what each turn took: each want is one turn's messages
// in their order.
func assertTurnsSaid(t *testing.T, sess *Session, want ...[]string) {
	t.Helper()
	var said [][]string
	for _, turn := range messagesByTurn(t, sess) {
		var texts []string
		for _, entry := range turn {
			texts = append(texts, entry.Message.Text())
		}
		said = append(said, texts)
	}
	if !slices.EqualFunc(said, want, slices.Equal[[]string]) {
		t.Fatalf("turns took the messages %q, want %q", said, want)
	}
	if snapshot := sess.clientMutations.snapshot(); snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) != 0 || len(snapshot.PendingExecutions) != 0 {
		t.Fatalf("accepted input is left over: active=%q queue=%d pending=%d", snapshot.ActiveTurnID, len(snapshot.InputQueue), len(snapshot.PendingExecutions))
	}
}

// Steering no turn took runs before what was sent after it, in a turn of its
// own, and rides in the turn of what was sent before it.
func TestLeftoverSteeringRunsInTheOrderItWasAccepted(t *testing.T) {
	t.Parallel()

	t.Run("a queue drained as steering ahead of a message queued after it", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-waiting", "waiting")
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-drain",
				ExpectedQueueRevision: sess.clientMutations.snapshot().QueueRevision,
			}); err != nil {
				t.Errorf("drain the queue: %v", err)
			}
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"waiting"}, []string{"after"})
	})

	t.Run("a steer between two queued messages", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-before", "before")
			steerMutation(t, sess, "steer")
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"before", "steer"}, []string{"after"})
	})

	t.Run("a steer ahead of a start", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		startMutation(t, sess, "start")
		if state := sess.WireState(); appwire.IsRestingThreadStatus(state) {
			t.Fatalf("a session with a start to run reads %q", state)
		}

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"steer"}, []string{"start"})
	})

	t.Run("a steer behind a start", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		startMutation(t, sess, "start")
		steerMutation(t, sess, "steer")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"start", "steer"})
	})

	t.Run("after a crash", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		steerMutation(t, crashed, "steer")
		queueOneMutation(t, crashed, "cm-after", "after")
		restored := restoreOrderTestCrash(t, crashed, dir)

		runServeProbes(t, restored)
		assertTurnsSaid(t, restored, []string{"steer"}, []string{"after"})
	})

	// A Stop parked everything, so the message that lets it go runs ahead of it.
	t.Run("a start that releases parked steering", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-parked", "parked")
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		startMutation(t, sess, "start")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"start", "steer"}, []string{"parked"})
	})

	// A store an older daemon wrote does not always say when a message was
	// accepted. The queued message then goes first, as it did for that daemon.
	for side, forget := range map[string]func(*clientMutationSnapshot){
		"queued message": func(snapshot *clientMutationSnapshot) {
			record := snapshot.Journal["cm-queued"]
			record.StableTurnID = ""
			snapshot.Journal["cm-queued"] = record
		},
		"steer": func(snapshot *clientMutationSnapshot) {
			record, pending := snapshot.Journal["cm-steer"], snapshot.PendingExecutions["cm-steer"]
			record.StableTurnID, pending.TurnID = "turn_legacy", "turn_legacy"
			snapshot.Journal["cm-steer"], snapshot.PendingExecutions["cm-steer"] = record, pending
		},
	} {
		t.Run("no place saved for the "+side, func(t *testing.T) {
			t.Parallel()
			sess := newOrderTestSession(t, t.TempDir(), nil)
			steerMutation(t, sess, "steer")
			queueOneMutation(t, sess, "cm-queued", "queued")
			if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
				forget(snapshot)
				return nil
			}); err != nil {
				t.Fatalf("write the older store: %v", err)
			}

			runServeProbes(t, sess)
			assertTurnsSaid(t, sess, []string{"queued", "steer"})
		})
	}

	// Another session's message is not the person's: it opens a turn only when
	// nothing the person sent waits for one.
	t.Run("another session's message behind a message queued after it", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		acceptPeerMessageForTest(t, sess, peerMessageForTest("cm-peer", "peer"))
		queueOneMutation(t, sess, "cm-queued", "queued")

		runServeProbes(t, sess)
		turns := messagesByTurn(t, sess)
		if len(turns) != 1 || len(turns[0]) != 2 || turns[0][0].Message.Text() != "queued" || turns[0][1].SteeringSource != events.SteeringSourcePeer {
			t.Fatalf("the messages took %d turns, want one: the person's, with the other session's behind it", len(turns))
		}
	})

	// A steer the transcript holds and the store could not mark waits for no
	// turn, so nothing waits for it.
	t.Run("a recorded steer the store did not mark", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-queued", "queued")
		recordSteerWithFailedIncorporation(t, sess, "cm-steer")

		queued, err := sess.popQueueHeadRefusingPoison()
		if err != nil || queued.ClientMutationID != "cm-queued" {
			t.Fatalf("the message behind the recorded steer: claimed %q, %v", queued.ClientMutationID, err)
		}
	})

	// A steer the disk alone refused waits for the next wake; the message behind
	// it does not.
	t.Run("a steer the disk refused", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		refusal := refuseSteerAppends(sess, "cm-steer")
		refusal.refuse.Store(true)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-queued", "queued")
		if _, _, err := sess.ProcessPendingUserInput(tripwireCtx(t), nil); err == nil {
			t.Fatal("the refused steer's turn reported no failure")
		}
		if turnID, ran, err := sess.ProcessPendingUserInput(tripwireCtx(t), nil); err != nil || !ran {
			t.Fatalf("the message behind the refused steer: turn %q, ran=%v, %v", turnID, ran, err)
		}
		refusal.refuse.Store(false)
		sess.wakeForPendingSteering()

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"queued"}, []string{"steer"})
	})
}

// A start that waits is a message that waits: steering the queue takes it along
// in its place, unless it has a turn of its own to open.
func TestDrainKeepsWaitingStartsInTheOrderTheyWereAccepted(t *testing.T) {
	t.Parallel()
	const all = "before\n\nstart\n\nbetween\n\nsteer"
	sendAll := func(t *testing.T, sess *Session) {
		t.Helper()
		queueOneMutation(t, sess, "cm-before", "before")
		startMutation(t, sess, "start")
		queueOneMutation(t, sess, "cm-between", "between")
		receipt := drainMutation(t, sess, sess.clientMutations.snapshot().QueueRevision, "steer")
		if want := []string{"cm-before", "cm-start", "cm-between"}; !slices.Equal(receipt.ConsumedClientMutationIDs, want) {
			t.Errorf("the drain reports %q as taken, want %q", receipt.ConsumedClientMutationIDs, want)
		}
	}

	t.Run("after the last model call of the turn that runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			sendAll(t, sess)
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{all})
		said := messagesByTurn(t, sess)[1][0]
		if want := []string{"client:cm-before", "client:cm-between", "client:cm-drain", "client:cm-start"}; !slices.Equal(said.ConversationInputIDs, want) {
			t.Fatalf("the steered words name the messages %q, want %q", said.ConversationInputIDs, want)
		}
	})

	t.Run("into the turn that runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			sendAll(t, sess)
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call-1", Name: "missing_tool", Arguments: []byte(`{}`)})
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running", all})
	})

	t.Run("a start with nothing ahead of it", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		startMutation(t, sess, "start")
		queueOneMutation(t, sess, "cm-after", "after")
		drainMutation(t, sess, sess.clientMutations.snapshot().QueueRevision, "steer")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"start", "after\n\nsteer"})
	})

	t.Run("a start no turn runs ahead of", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		sendAll(t, sess)

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{all})
	})

	t.Run("the reply to a question", func(t *testing.T) {
		t.Parallel()
		reply := sysmsg.AnswersMarker + "\nyes"
		sess := newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
		})
		asked := false
		sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
			if asked {
				return
			}
			asked = true
			if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "cm-reply",
				Input:            []appwire.InputItem{{Type: "text", Text: reply}},
			}); err != nil {
				t.Errorf("answer: %v", err)
			}
			queueOneMutation(t, s, "cm-after", "after")
			drainMutation(t, s, s.clientMutations.snapshot().QueueRevision, "steer")
		}
		startMutation(t, sess, "asks")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"asks"}, []string{reply, "after\n\nsteer"})
	})

	t.Run("a start accepted last, by a drain without words", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-before", "before")
			startMutation(t, sess, "start")
			drainMutation(t, sess, sess.clientMutations.snapshot().QueueRevision, "")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"before\n\nstart"})
	})

	t.Run("a spoken start", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		var heard *appwire.VoicePresentationContext
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			heard = voicePresentationFixture(sess.ID())
			if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "cm-spoken",
				Input:            []appwire.InputItem{{Type: "text", Text: "spoken", VoicePresentation: heard}},
			}); err != nil {
				t.Errorf("speak: %v", err)
			}
			queueOneMutation(t, sess, "cm-after", "after")
			drainMutation(t, sess, sess.clientMutations.snapshot().QueueRevision, "steer")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"spoken", "after\n\nsteer"})
		if said := messagesByTurn(t, sess)[1][0]; !reflect.DeepEqual(said.VoicePresentation, heard) {
			t.Fatalf("the spoken words carry the evidence %+v, want %+v", said.VoicePresentation, heard)
		}
	})

	// It named its turn when it was accepted, and its sender follows that turn. A
	// turn that a restarted daemon begins on its own comes first and takes nothing
	// from it.
	t.Run("a start for a session at rest", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		scheduled, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "cm-scheduled",
			Input:            []appwire.InputItem{{Type: "text", Text: "scheduled"}},
			RequireIdle:      true,
		})
		if err != nil {
			t.Fatalf("start the scheduled run: %v", err)
		}
		crashed.Close()

		var restored *Session
		restored = restoreOrderTestSession(t, dir, crashed.ID(), func(llm.Request) llm.Response {
			queueOneMutation(t, restored, "cm-after", "after")
			drainMutation(t, restored, restored.clientMutations.snapshot().QueueRevision, "steer")
			return agenttest.FinalResponse("done")
		})
		markServed(t, restored)
		restored.SetClientMutationStartWakeFunc(func() {})
		enqueueCompletedJobNotification(t, restored, "finished-job")
		if _, err := restored.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("run the notification: %v", err)
		}
		runServeProbes(t, restored)
		assertTurnsSaid(t, restored, []string{"scheduled"}, []string{"after\n\nsteer"})
		if ran := messagesByTurn(t, restored)[0][0].TurnID; ran != scheduled.Turn.ID {
			t.Fatalf("the scheduled words ran in turn %q, want %q, which their sender follows", ran, scheduled.Turn.ID)
		}
	})
}

// A daemon can die when it has reserved the messages of a drain and has not
// steered them. They still wait then, and each is said once.
func TestADrainCutOffWithItsDaemonLeavesItsMessagesWaiting(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ranFirst, sentAgain bool
		taken               []string
		want                [][]string
	}{
		"the drain is not sent again": {
			ranFirst: true,
			want:     [][]string{{"queued"}, {"start"}},
		},
		"the drain is sent again": {
			sentAgain: true,
			taken:     []string{"cm-queued", "cm-start"},
			want:      [][]string{{"queued\n\nstart\n\nsteer"}},
		},
		"the drain is sent again when they have run": {
			ranFirst: true, sentAgain: true,
			want: [][]string{{"queued"}, {"start"}, {"steer"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, image := t.TempDir(), t.TempDir()
			crashed := newOrderTestSession(t, dir, nil)
			queueOneMutation(t, crashed, "cm-queued", "queued")
			startMutation(t, crashed, "start")
			drain := appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-drain",
				ExpectedQueueRevision: crashed.clientMutations.snapshot().QueueRevision,
				Input:                 []appwire.InputItem{{Type: "text", Text: "steer"}},
			}
			crashed.clientMutations.faults.BeforeEffectSnapshotRename = func() error {
				copyCrashImage(t, dir, image)
				return errors.New("the daemon died")
			}
			if _, err := crashed.AcceptClientMutationDrainAsSteer(drain); err == nil {
				t.Fatal("the drain was applied, want it cut off")
			}
			crashed.clientMutations.faults.BeforeEffectSnapshotRename = nil
			crashed.Close()

			restored := restoreOrderTestSession(t, image, crashed.ID(), nil)
			if tc.ranFirst {
				runServeProbes(t, restored)
			}
			if tc.sentAgain {
				drained, err := restored.AcceptClientMutationDrainAsSteer(drain)
				if err != nil || !slices.Equal(drained.Receipt.ConsumedClientMutationIDs, tc.taken) {
					t.Fatalf("the drain sent again took %q, %v, want %q", drained.Receipt.ConsumedClientMutationIDs, err, tc.taken)
				}
				runServeProbes(t, restored)
			}
			assertTurnsSaid(t, restored, tc.want...)
		})
	}
}

// A start a drain took along is settled like the queued messages beside it. The
// client that sent it learns so after the daemon is gone, and its words run once.
func TestAStartTakenByADrainIsSettledForItsClientAfterARestart(t *testing.T) {
	t.Parallel()
	taken := []string{"cm-queued", "cm-start"}
	assertSettled := func(t *testing.T, receipts []appwire.MutationReceipt) {
		t.Helper()
		if len(receipts) != len(taken) {
			t.Fatalf("receipts = %+v, want one for each of %q", receipts, taken)
		}
		for i, receipt := range receipts {
			if receipt.ClientMutationID != taken[i] || receipt.Disposition != appwire.MutationDispositionApplied ||
				receipt.ProjectionState != appwire.MutationProjectionRemoved || receipt.TurnID != "" {
				t.Errorf("receipt = %+v, want %q applied and removed, with no turn of its own", receipt, taken[i])
			}
		}
	}

	for name, ran := range map[string]bool{"before the steered words ran": false, "after the steered words ran": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, image := t.TempDir(), t.TempDir()
			crashed := newOrderTestSession(t, dir, nil)
			queueOneMutation(t, crashed, "cm-queued", "queued")
			startMutation(t, crashed, "start")
			drainMutation(t, crashed, crashed.clientMutations.snapshot().QueueRevision, "steer")
			if ran {
				runServeProbes(t, crashed)
			}
			copyCrashImage(t, dir, image)
			crashed.Close()

			saved, err := ReadPersistedClientMutationStatus(image, crashed.ID(), taken)
			if err != nil {
				t.Fatalf("read the receipts with no daemon: %v", err)
			}
			assertSettled(t, saved)

			restored := restoreOrderTestSession(t, image, crashed.ID(), nil)
			assertSettled(t, restored.ClientMutationStatus(taken))
			again, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "cm-start",
				Input:            []appwire.InputItem{{Type: "text", Text: "start"}},
			})
			if err != nil {
				t.Fatalf("send the start again: %v", err)
			}
			if again.Receipt.Disposition != appwire.MutationDispositionReplayed || again.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
				t.Errorf("the start sent again is answered %+v, want replayed and removed", again.Receipt)
			}

			runServeProbes(t, restored)
			assertTurnsSaid(t, restored, []string{"queued\n\nstart\n\nsteer"})
			assertSettled(t, restored.ClientMutationStatus(taken))
		})
	}
}

func TestHeadlessLeftoverSteeringRunsInTheOrderItWasAccepted(t *testing.T) {
	t.Parallel()
	actor := schema.SessionActor{Kind: "human"}
	steer := func(t *testing.T, store *HeadlessClientMutationStore) {
		t.Helper()
		if _, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
			ClientMutationID: "steer", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("steer"),
		}, actor); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(t *testing.T, store *HeadlessClientMutationStore) {
		t.Helper()
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("queue"),
		}, actor); err != nil {
			t.Fatal(err)
		}
	}
	start := func(t *testing.T, store *HeadlessClientMutationStore) {
		t.Helper()
		acceptHeadlessStart(t, store, "start", "start", false)
	}
	type send = func(*testing.T, *HeadlessClientMutationStore)
	for name, tc := range map[string]struct {
		sent []send
		want []HeadlessInputKind
	}{
		"a steer before a queued message": {sent: []send{steer, queue}, want: []HeadlessInputKind{HeadlessInputSteering, HeadlessInputQueue}},
		"a steer after a queued message":  {sent: []send{queue, steer}, want: []HeadlessInputKind{HeadlessInputQueue}},
		"a steer before a start":          {sent: []send{steer, start}, want: []HeadlessInputKind{HeadlessInputSteering, HeadlessInputStart}},
		"a steer after a start":           {sent: []send{start, steer}, want: []HeadlessInputKind{HeadlessInputStart}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
			for _, message := range tc.sent {
				message(t, store)
			}
			var ran []HeadlessInputKind
			for {
				claim, ok, err := store.ClaimNextTurn(false)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
				ran = append(ran, claim.Kind)
				if err := store.IncorporateClaim(claim); err != nil {
					t.Fatal(err)
				}
				if err := store.CompleteTurn(claim, "terminal"); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Equal(ran, tc.want) {
				t.Fatalf("claims ran as %v, want %v", ran, tc.want)
			}
		})
	}
}

// A Stop parks what waited behind the turn it ended. A start behind a parked
// message waits with it, and behind the start that lets them all go.
func TestAStartWaitsBehindWhatAStopParked(t *testing.T) {
	t.Parallel()

	stopped := func(t *testing.T, sent ...func(*Session)) (*Session, string) {
		t.Helper()
		dir := t.TempDir()
		sess := newOrderTestSession(t, dir, nil)
		startMutation(t, sess, "running")
		if _, err := sess.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		for _, send := range sent {
			send(sess)
		}
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		return sess, dir
	}
	queued := func(sess *Session) { queueOneMutation(t, sess, "cm-parked", "parked") }
	steered := func(sess *Session) { steerMutation(t, sess, "steer") }
	started := func(sess *Session) { startMutation(t, sess, "start") }

	for name, tc := range map[string]struct {
		sent    []func(*Session)
		release func(*testing.T, *Session)
		want    [][]string
	}{
		"released by a start": {
			sent:    []func(*Session){queued, started},
			release: func(t *testing.T, sess *Session) { startMutation(t, sess, "again") },
			want:    [][]string{{"running"}, {"again"}, {"parked"}, {"start"}},
		},
		"released by a queued message": {
			sent:    []func(*Session){queued, started},
			release: func(t *testing.T, sess *Session) { queueOneMutation(t, sess, "cm-again", "again") },
			want:    [][]string{{"running"}, {"parked"}, {"start"}, {"again"}},
		},
		"behind a steer, released by a start": {
			sent:    []func(*Session){steered, started},
			release: func(t *testing.T, sess *Session) { startMutation(t, sess, "again") },
			want:    [][]string{{"running"}, {"again", "steer"}, {"start"}},
		},
		"when the parked message is cancelled": {
			sent: []func(*Session){queued, started},
			release: func(t *testing.T, sess *Session) {
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel"}); err != nil {
					t.Fatalf("cancel: %v", err)
				}
			},
			want: [][]string{{"running"}, {"start"}},
		},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart=%t", name, restart), func(t *testing.T) {
				t.Parallel()
				sess, dir := stopped(t, tc.sent...)
				if restart {
					sess = restoreOrderTestCrash(t, sess, dir)
				}
				if state := sess.WireState(); !appwire.IsRestingThreadStatus(state) {
					t.Fatalf("a session whose input a Stop parked reads %q", state)
				}
				runServeProbes(t, sess)
				if turns := messagesByTurn(t, sess); len(turns) != 1 {
					t.Fatalf("%d turns ran before the person spoke again, want only the stopped one", len(turns))
				}

				tc.release(t, sess)
				runServeProbes(t, sess)
				assertTurnsSaid(t, sess, tc.want...)
			})
		}
	}

	t.Run("a start ahead of the parked messages runs", func(t *testing.T) {
		t.Parallel()
		sess, _ := stopped(t, started, queued)

		runServeProbes(t, sess)
		if turns := messagesByTurn(t, sess); len(turns) != 2 || turns[1][0].Message.Text() != "start" {
			t.Fatalf("%d turns ran, want the stopped one and the start's", len(turns))
		}
	})
}

func TestHeadlessStartWaitsBehindWhatAStopParked(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	claim := func() string {
		t.Helper()
		claimed, ok, err := store.ClaimNextTurn(false)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return ""
		}
		if err := store.IncorporateClaim(claimed); err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteTurn(claimed, "terminal"); err != nil {
			t.Fatal(err)
		}
		return claimed.ClientMutationID
	}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "parked", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("parked"),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatal(err)
	}
	acceptHeadlessStart(t, store, "start", "start", false)
	if err := store.store.mutate(func(snapshot *clientMutationSnapshot) error {
		snapshot.QueueHeld, snapshot.ActiveTurnID = true, ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ran := claim(); ran != "" {
		t.Fatalf("%q ran out of a parked store", ran)
	}
	acceptHeadlessStart(t, store, "again", "again", false)
	if ran := []string{claim(), claim(), claim(), claim()}; !slices.Equal(ran, []string{"again", "parked", "start", ""}) {
		t.Fatalf("claims ran as %q", ran)
	}
}

// restoreOrderTestCrash restores crashed from the files it has written so far.
func restoreOrderTestCrash(t *testing.T, crashed *Session, dir string) *Session {
	t.Helper()
	image := t.TempDir()
	copyCrashImage(t, dir, image)
	crashed.Close()
	meta, err := schema.LoadSessionMeta(image, crashed.ID())
	if err != nil {
		t.Fatalf("load the session: %v", err)
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", answers(nil)...))
	restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(image), meta,
		RestoreSessionConfig{StateDir: image, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("restore the session: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

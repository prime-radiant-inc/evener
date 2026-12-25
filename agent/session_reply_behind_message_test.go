package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// replyMutation answers the open question of sess with text and requires the
// reply to be accepted, or to go back.
func replyMutation(t *testing.T, sess *Session, id, text string, accepted bool) {
	t.Helper()
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: headlessTextInput(text)})
	if (err == nil) != accepted || err != nil && !isClientMutationConflict(err) {
		t.Errorf("reply %s %q was answered with %v, want it accepted: %v", id, text, err, accepted)
	}
}

// A question takes one reply. A message that answers nothing leaves it to be
// answered, whatever the message was sent as and however far its turn is, and
// so does a Stop.
func TestAQuestionTakesOneReply(t *testing.T) {
	t.Parallel()
	const composed = "[answers]\n1. right"
	revision := uint64(1)
	named := func(turnID, callID string) *schema.AskResolution {
		return &schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: turnID, CallID: callID}}}
	}
	said := func(text string, resolution *schema.AskResolution) schema.Turn {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
		turn.AskResolution = resolution
		turn.TurnID = "turn_m2"
		return turn
	}
	ended := schema.Turn{Kind: schema.TurnCompletion, TurnID: "turn_m2"}
	reopened := schema.Turn{Kind: schema.TurnReopen, TurnID: "turn_m2"}
	spoke := schema.NewTurn(schema.TurnAssistant, llm.Assistant("I see"))
	steered := func(source, kind, text string) schema.Turn {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
		turn.SteeringSource, turn.SteeringKind = source, kind
		return turn
	}
	asked := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask1", askUserToolName, "posted", false))
	asked.TurnID = "turn_m1"
	refusedAsk := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask2", askUserToolName, "refused", true))
	for name, tc := range map[string]struct {
		conversation []schema.Turn
		method       string // of a message whose turn is not over for the journal
		state        string
		text         string
		revision     *uint64
		accepted     bool
	}{
		"nothing was said":                      {accepted: true},
		"a message ran":                         {conversation: []schema.Turn{asked, said("go on", nil)}, accepted: true},
		"a message waits":                       {method: clientMutationMethodStart, state: "accepted", text: "go on", accepted: true},
		"a message is about to run":             {method: clientMutationMethodStart, state: "claimed", text: "go on", accepted: true},
		"a queued message is about to run":      {method: clientMutationMethodQueue, state: "claimed", text: "go on", accepted: true},
		"a steer went in":                       {conversation: []schema.Turn{asked, steered(events.SteeringSourceUser, "", "go on")}, accepted: true},
		"a Stop closed the question":            {conversation: []schema.Turn{asked, steered("", events.SteeringKindInterrupted, "stopped")}, accepted: true},
		"the session asked again":               {conversation: []schema.Turn{asked, said(composed, nil), asked}, accepted: true},
		"a reply was stopped before it ran":     {method: clientMutationMethodStart, state: appwire.PendingMutationEnded, text: composed, accepted: true},
		"a reply to the question before ran":    {conversation: []schema.Turn{asked, said(composed, named("turn_m0", "ask1"))}, accepted: true},
		"the turn of a reply ended unread":      {conversation: []schema.Turn{asked, said(composed, nil), ended}, accepted: true},
		"a reply waits":                         {method: clientMutationMethodStart, state: "accepted", text: composed},
		"a reply is about to run":               {method: clientMutationMethodStart, state: "claimed", text: composed},
		"words that name the question wait":     {method: clientMutationMethodStart, state: "accepted", text: "right", revision: &revision},
		"a reply ran":                           {conversation: []schema.Turn{asked, said(composed, nil)}},
		"words that name the question ran":      {conversation: []schema.Turn{asked, said("right", named("turn_m1", "ask1"))}},
		"a reply was read":                      {conversation: []schema.Turn{asked, said(composed, nil), spoke, ended}},
		"a reply was read in a later turn":      {conversation: []schema.Turn{asked, said(composed, nil), ended, said("go on", nil), spoke}},
		"the turn of a reply runs again":        {conversation: []schema.Turn{asked, said(composed, nil), ended, reopened}, method: clientMutationMethodStart, state: "incorporated", text: composed},
		"the turn of a reply will run again":    {conversation: []schema.Turn{asked, said(composed, nil), ended}, method: clientMutationMethodStart, state: "incorporated", text: composed},
		"a message ran behind the reply":        {conversation: []schema.Turn{asked, said(composed, nil), said("go on", nil)}},
		"a question after the reply went amiss": {conversation: []schema.Turn{asked, said(composed, nil), refusedAsk}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, err := newClientMutationStore(t.TempDir(), "session")
			if err != nil {
				t.Fatal(err)
			}
			if tc.state != "" {
				if err := store.mutate(func(snapshot *clientMutationSnapshot) error {
					snapshot.PendingExecutions["earlier"] = appwire.PendingMutation{
						ClientMutationID: "earlier", Method: tc.method, TurnID: "turn_m2", ExecutionState: tc.state, Input: headlessTextInput(tc.text),
					}
					snapshot.Journal["earlier"] = clientMutationRecord{
						ClientMutationID: "earlier", Method: tc.method, StableTurnID: "turn_m2", PayloadHash: "earlier", AttemptGeneration: 1,
						OperationState: clientMutationOperationApplied, ExecutionState: tc.state, ProjectionState: appwire.MutationProjectionPending,
						Preconditions: clientMutationPreconditions{ExpectedAskRevision: tc.revision},
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			native := &Session{clientMutations: store}
			for _, turn := range tc.conversation {
				native.conversation.reply = native.conversation.reply.after(turn)
			}
			headless := &HeadlessClientMutationStore{store: store, cfg: HeadlessClientMutationConfig{QuestionReplied: native.QuestionReplied}}
			for id, accept := range map[string]func(appwire.TurnStartParams, schema.SessionActor) (appwire.TurnStartResponse, error){
				"native": native.AcceptClientMutationStartAs,
				"headless": func(params appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
					return headless.AcceptTurnStart(params, actor, false)
				},
			} {
				_, err := accept(appwire.TurnStartParams{
					ClientMutationID: id, Input: headlessTextInput("[answers]\n1. left"),
				}, schema.SessionActor{Kind: "human"})
				if (err == nil) != tc.accepted || err != nil && !isClientMutationConflict(err) {
					t.Fatalf("the reply to a %s session was answered with %v, want it accepted: %v", id, err, tc.accepted)
				}
				if _, waits := store.committed().PendingExecutions[id]; waits != tc.accepted {
					t.Fatalf("the reply to a %s session waits for its turn: %v, want %v", id, waits, tc.accepted)
				}
				if err := store.mutate(func(snapshot *clientMutationSnapshot) error {
					delete(snapshot.PendingExecutions, id)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A reply that is accepted and takes its place in the conversation while another
// one is on its way into the journal is seen there.
func TestAReplyIsRefusedBehindOneThatRanMeanwhile(t *testing.T) {
	t.Parallel()
	store, err := newClientMutationStore(t.TempDir(), "session")
	if err != nil {
		t.Fatal(err)
	}
	taken := questionTaken(store, questionReply{}, func() bool { return false })
	now := store.snapshot()
	if taken(&now) {
		t.Fatal("a question nobody answered has a reply")
	}
	now.PendingExecutions["earlier"] = appwire.PendingMutation{
		ClientMutationID: "earlier", Method: clientMutationMethodStart, ExecutionState: "incorporated", Input: headlessTextInput("[answers]\n1. right"),
	}
	if !taken(&now) {
		t.Fatal("the reply that ran meanwhile is not seen")
	}
}

// A message that reaches the session just before the person's answer does not
// take the question from it. Both run, in the order they were sent, and the
// answer of somebody else still goes back.
func TestAnAnswerRunsBehindTheMessageSentBeforeIt(t *testing.T) {
	t.Parallel()
	const answer, late = "[answers]\n1. [Deploy] → \"now\"", "[answers]\n1. [Deploy] → \"wait\""
	// asks scripts a model whose first turn puts a question to the person.
	asks := func(steps ...func()) []func(llm.Request) llm.Response {
		script := answers(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
		})
		for i, step := range steps {
			script[i+1] = func(llm.Request) llm.Response {
				step()
				return agenttest.FinalResponse("done")
			}
		}
		return script
	}
	atTheQuestion := func(sess *Session, do func()) {
		asked := false
		sess.cfg.testOnly.afterCommunicateBoundary = func(*Session) {
			if !asked {
				asked = true
				do()
			}
		}
	}

	t.Run("after the question", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}), withSteps(asks()...))
		startMutation(t, sess, "asks")
		runServeProbes(t, sess)
		startMutation(t, sess, "message")
		replyMutation(t, sess, "cm-answer", answer, true)
		replyMutation(t, sess, "cm-late", late, false)
		runServeProbes(t, sess)
		replyMutation(t, sess, "cm-latest", late, false)
		assertRanInOrder(t, sess, "asks", "message", answer)
	})

	t.Run("while the message runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}), withSteps(asks(func() {
			replyMutation(t, sess, "cm-answer", answer, true)
			replyMutation(t, sess, "cm-late", late, false)
		}, func() {
			replyMutation(t, sess, "cm-later", late, false)
		})...))
		startMutation(t, sess, "asks")
		runServeProbes(t, sess)
		startMutation(t, sess, "message")
		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "asks", "message", answer)
	})

	t.Run("a message from before the question", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}), withSteps(asks()...))
		atTheQuestion(sess, func() {
			replyMutation(t, sess, "cm-answer", answer, true)
			replyMutation(t, sess, "cm-late", late, false)
		})
		startMutation(t, sess, "asks")
		startMutation(t, sess, "message")
		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "asks", "message", answer)
	})

	t.Run("beside a steer", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}), withSteps(asks()...))
		startMutation(t, sess, "asks")
		runServeProbes(t, sess)
		steerMutation(t, sess, "steer")
		startMutation(t, sess, "message")
		replyMutation(t, sess, "cm-answer", answer, true)
		replyMutation(t, sess, "cm-late", late, false)
		runServeProbes(t, sess)
		var said []string
		for _, turn := range messagesByTurn(t, sess) {
			for _, entry := range turn {
				said = append(said, entry.Message.Text())
			}
		}
		if want := []string{"asks", "steer", "message", answer}; !slices.Equal(said, want) {
			t.Fatalf("the session took %q, want %q", said, want)
		}
	})

	t.Run("after a restart", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}), withSteps(asks()...))
		startMutation(t, crashed, "asks")
		runServeProbes(t, crashed)
		startMutation(t, crashed, "message")
		replyMutation(t, crashed, "cm-answer", answer, true)
		crashed.Close()

		restored := restoreOrderTestSession(t, dir, crashed.ID(), nil)
		replyMutation(t, restored, "cm-late", late, false)
		replyMutation(t, restored, "cm-answer", answer, true)
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "asks", "message", answer)
		restored.Close()

		again := restoreOrderTestSession(t, dir, crashed.ID(), nil)
		replyMutation(t, again, "cm-latest", late, false)
		startMutation(t, again, "follow-up")
		runServeProbes(t, again)
		assertRanInOrder(t, again, "asks", "message", answer, "follow-up")
	})
}

// An answer settles the questions it was given for. One that the session asks
// before the answer runs stays open, and takes a reply of its own.
func TestAnAnswerLeavesALaterQuestionOpen(t *testing.T) {
	t.Parallel()
	const first, second = "[answers]\n1. [DB choice] → \"SQLite\"", "[answers]\n1. [DB choice] → \"Postgres\""
	requireOpen := func(t *testing.T, sess *Session, want ...string) {
		t.Helper()
		_, state := sess.PendingAskSnapshot()
		var open []string
		for _, call := range state.Calls {
			open = append(open, call.CallID)
		}
		if !slices.Equal(open, want) {
			t.Fatalf("the session still asks %q, want %q", open, want)
		}
	}
	runOne := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, ran, err := sess.ProcessClientMutationStart(tripwireCtx(t), nil); err != nil || !ran {
			t.Fatalf("no start ran: %v", err)
		}
	}
	for name, whileTheAnswerWaits := range map[string]bool{
		"answered while the first answer waits": true,
		"answered after a restart":              false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ask := func(id string) func(llm.Request) llm.Response {
				return func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(askUserCall(id, askUserArgsValid()))
				}
			}
			script := answers(ask("ask1"))
			script[1] = ask("ask2")
			sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}), withSteps(script...))
			sess.SetClientMutationStartWakeFunc(func() {})
			startMutation(t, sess, "asks")
			runOne(t, sess)
			requireOpen(t, sess, "ask1")

			startMutation(t, sess, "message")
			replyMutation(t, sess, "cm-first", first, true)
			runOne(t, sess)
			requireOpen(t, sess, "ask2")
			if whileTheAnswerWaits {
				replyMutation(t, sess, "cm-second", second, true)
				replyMutation(t, sess, "cm-late", first, false)
			}
			runOne(t, sess)
			requireOpen(t, sess, "ask2")

			sess.Close()
			restored := restoreOrderTestSession(t, dir, sess.ID(), nil)
			requireOpen(t, restored, "ask2")
			replyMutation(t, restored, "cm-second", second, true)
			replyMutation(t, restored, "cm-later", first, false)
			runServeProbes(t, restored)
			requireOpen(t, restored)
			assertRanInOrder(t, restored, "asks", "message", first, second)
		})
	}
}

// An answer the model never got to is not lost to the question: the person can
// give it again, and does not have to once the model has read it.
func TestAnAnswerTheModelNeverGotToCanBeGivenAgain(t *testing.T) {
	t.Parallel()
	const answer = "[answers]\n1. [Deploy] → \"now\""
	run := func(t *testing.T, s *Session) {
		t.Helper()
		if _, ran, err := s.ProcessClientMutationStart(tripwireCtx(t), nil); !ran {
			t.Fatalf("no start ran: %v", err)
		}
	}
	atTheQuestion := func(t *testing.T) (*Session, *executionAdapter) {
		t.Helper()
		s, adapter := newExecutionSession(t)
		s.SetClientMutationStartWakeFunc(func() {})
		adapter.script(func(context.Context) (llm.Response, error) {
			return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid())), nil
		})
		startMutation(t, s, "asks")
		run(t, s)
		if question, _ := s.PendingAskSnapshot(); question == nil {
			t.Fatal("the session asks nothing")
		}
		return s, adapter
	}

	t.Run("the provider refused the request", func(t *testing.T) {
		t.Parallel()
		s, adapter := atTheQuestion(t)
		adapter.script(func(context.Context) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "no", nil, nil)
		})
		replyMutation(t, s, "cm-answer", answer, true)
		run(t, s)
		replyMutation(t, s, "cm-again", answer, true)
		run(t, s)
		replyMutation(t, s, "cm-late", answer, false)
		assertRanInOrder(t, s, "asks", answer, answer)
	})

	t.Run("the person stopped it", func(t *testing.T) {
		t.Parallel()
		s, adapter := atTheQuestion(t)
		asked := make(chan struct{})
		adapter.script(func(ctx context.Context) (llm.Response, error) {
			close(asked)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		})
		replyMutation(t, s, "cm-answer", answer, true)
		ctx, cancel := context.WithCancel(tripwireCtx(t))
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, _, _ = s.ProcessClientMutationStart(ctx, nil)
		}()
		<-asked
		if err := stopTurn(s, func() { cancel(); <-ended }); err != nil {
			t.Fatal(err)
		}
		replyMutation(t, s, "cm-again", answer, true)
		run(t, s)
		replyMutation(t, s, "cm-late", answer, false)
		assertRanInOrder(t, s, "asks", answer, answer)
	})

	t.Run("the disk cut it short", func(t *testing.T) {
		t.Parallel()
		// The turn goes on by itself once the disk has room, so no other answer
		// is taken meanwhile.
		r := newDiskRun(t)
		r.adapter.script(func(context.Context) (llm.Response, error) {
			return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid())), nil
		})
		startMutation(t, r.Session, "asks")
		if err := runAcceptedInput(r.Session); err != nil {
			t.Fatal(err)
		}
		r.fillBehind(recordedKind(schema.TurnUserInput))
		r.answers(2)
		replyMutation(t, r.Session, "cm-answer", answer, true)
		_ = runAcceptedInput(r.Session)
		r.requireStopped(t)
		replyMutation(t, r.Session, "cm-meanwhile", answer, false)
		r.heal()
		replyMutation(t, r.Session, "cm-room", answer, false)
		if err := runAcceptedInput(r.Session); err != nil {
			t.Fatalf("the turn did not go on: %v", err)
		}
		replyMutation(t, r.Session, "cm-late", answer, false)
		assertRanInOrder(t, r.Session, "asks", answer)
	})

	t.Run("the daemon died", func(t *testing.T) {
		t.Parallel()
		crashed, _ := atTheQuestion(t)
		replyMutation(t, crashed, "cm-answer", answer, true)
		if _, err := crashed.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatal(err)
		}
		crashed.Close()
		// The next daemon runs the turn again, so the answer is not needed twice.
		restored := restoreOrderTestSession(t, crashed.cfg.StateDir, crashed.ID(), nil)
		runServeProbes(t, restored)
		replyMutation(t, restored, "cm-late", answer, false)
		assertRanInOrder(t, restored, "asks", answer)
	})
}

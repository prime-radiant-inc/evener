package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const owedNews = "OWED_NEWS: the suite passed"

// owedNewsRoot is a conversation whose process died while its idle delegate was
// owed news. Nothing in the restored process works on that delegate, so only a
// notification wake of the root passes the news on. The wakes are queued for
// the test to serve, the way the serve loop's input channel does.
type owedNewsRoot struct {
	*Session
	fixture coldDelegateFixture
	wakes   atomic.Int32
	// told counts the model calls that showed the delegate its news.
	told atomic.Int32
	// calls counts the root's own model calls, from 0.
	calls atomic.Int32
	// reply answers the root's own model calls; an error refuses the call.
	reply func(call int) (llm.Response, error)
	// holdDelegate, when set, keeps the delegate in its model call.
	holdDelegate chan struct{}
}

// owedNewsModel is the model of the root and of its delegate, told apart by the
// news only the delegate is shown.
type owedNewsModel struct{ r *owedNewsRoot }

func (m owedNewsModel) Name() string { return "openai" }

func (m owedNewsModel) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	response, err := agenttest.FinalResponse("the delegate read it"), error(nil)
	if requestContainsText(req, owedNews) {
		m.r.told.Add(1)
		if m.r.holdDelegate != nil {
			<-m.r.holdDelegate
		}
	} else {
		response, err = m.r.reply(int(m.r.calls.Add(1)) - 1)
	}
	response.Provider, response.Model = m.Name(), req.Model
	return response, err
}

func (m owedNewsModel) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func newOwedNewsFixture(t *testing.T) coldDelegateFixture {
	t.Helper()
	return newConfiguredOwedNewsFixture(t, nil)
}

func newConfiguredOwedNewsFixture(t *testing.T, configure func(*delegatestore.Descriptor)) coldDelegateFixture {
	t.Helper()
	fixture := newColdDelegateFixtureConfigured(t, "", configure)
	const attentionID = "watch:owed-news/1"
	appendColdAttentionRow(t, transcriptPath(fixture.stateDir, fixture.childID), fixture.childID, attentionID, owedNews)
	appendColdFixtureEvents(t, fixture, delegatestore.Event{
		Kind:            delegatestore.EventDelegateAttentionQueued,
		TS:              time.Unix(1_700_000_300, 0).UTC(),
		DelegateID:      fixture.delegateID,
		AttentionQueued: &delegatestore.AttentionQueued{AttentionID: attentionID, Committed: true},
	})
	return fixture
}

// killedProcess is the fixture as a process killed now leaves it. One that
// closes stops its delegates for good.
func killedProcess(t *testing.T, fixture coldDelegateFixture) coldDelegateFixture {
	t.Helper()
	image := filepath.Join(realTempDirForTest(t), "killed")
	copyCrashImage(t, fixture.stateDir, image)
	fixture.stateDir = image
	return fixture
}

func restoreOwedNewsRoot(t *testing.T, fixture coldDelegateFixture, reply func(call int) (llm.Response, error)) *owedNewsRoot {
	t.Helper()
	r := &owedNewsRoot{fixture: fixture, reply: reply}
	if r.reply == nil {
		r.reply = func(int) (llm.Response, error) { return agenttest.FinalResponse("noted"), nil }
	}
	fixture.client = llm.NewClient()
	fixture.client.Register(owedNewsModel{r})
	fixture.profile = withTestSessionNamer(fixture.client, NewOpenAIProfile("gpt-5.2"))
	r.Session = restoreSupervisionRoot(t, fixture, nil)
	r.SetNotifyFunc(func() { r.wakes.Add(1) })
	return r
}

// serveWakes runs the notification inputs the queued wakes start.
func (r *owedNewsRoot) serveWakes(t *testing.T) {
	t.Helper()
	for r.wakes.Swap(0) != 0 {
		if _, err := r.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("notification input: %v", err)
		}
	}
}

// requireTold serves the queued wakes and requires that they, or a turn before
// them, woke the delegate for its news once.
func (r *owedNewsRoot) requireTold(t *testing.T) {
	t.Helper()
	r.serveWakes(t)
	r.waitForDelegate(t)
	if told, starts := r.told.Load(), attentionRunStarts(t, r.fixture); told != 1 || starts != 1 {
		t.Fatalf("the delegate read its news %d times in %d runs, want once", told, starts)
	}
}

// waitForDelegate waits until the woken delegate rests again.
func (r *owedNewsRoot) waitForDelegate(t *testing.T) {
	t.Helper()
	if r.subagents.get(r.fixture.childID) == nil {
		t.Fatal("nothing woke the delegate for the news it is owed")
	}
	waitForStableSupervisionRun(t, r.Session, r.fixture.childID)
}

// News for a delegate whose wake an open question turned away goes out when the
// question's answer has run, however that turn ends.
func TestNewsOwedToADelegateGoesOutBehindTheAnsweredQuestion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fails bool
		hook  plugin.HookEvent
	}{
		{name: "answered"},
		{name: "the answer's turn fails", fails: true},
		{name: "a hook stops the answer's turn", hook: plugin.HookStop},
		{name: "a hook keeps the answer from the model", hook: plugin.HookUserPromptSubmit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), func(call int) (llm.Response, error) {
				switch {
				case call == 0:
					return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid())), nil
				case call == 1 && tc.fails:
					return llm.Response{}, refusedByProvider()
				}
				return agenttest.FinalResponse("noted"), nil
			})
			driveAsk(t, r.Session)
			r.serveWakes(t)
			if r.told.Load() != 0 {
				t.Fatal("the delegate was woken over an open question")
			}
			if tc.hook != "" {
				r.hookRunner = hooks.NewRunner(nil, "")
				r.hookRunner.Add(tc.hook, plugin.RegisteredHook{
					Matcher: "*", Type: "command", Timeout: 5,
					Command: `printf '%s' '{"continue":false,"stopReason":"enough"}'`,
				})
			}
			if _, err := r.ProcessInput(tripwireCtx(t), "Postgres", nil); (err != nil) != tc.fails {
				t.Fatalf("the answer's turn ended with %v", err)
			}
			r.requireTold(t)
		})
	}
}

// News that comes for a delegate while the session waits behind a prompt that a
// hook stopped goes out, and the session's own model is not asked for it.
func TestNewsOwedToADelegateGoesOutBehindAStoppedPrompt(t *testing.T) {
	t.Parallel()
	r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil)
	r.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
	r.mu.Lock()
	r.hookStoppedInput = true
	r.mu.Unlock()
	r.requireTold(t)
	if calls := r.calls.Load(); calls != 0 {
		t.Errorf("the session's own model was asked %d times", calls)
	}
}

// A Stop holds a delegate's news back with everything else, also over a restart;
// whatever the person sends next releases it.
func TestStopHoldsNewsOwedToADelegateUntilThePersonSpeaks(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{{Type: "text", Text: "go on"}}
	for name, speak := range map[string]func(*Session) error{
		"start": func(s *Session) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "next", Input: input})
			return err
		},
		"queue": func(s *Session) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "next", Input: input})
			return err
		},
		"steer": func(s *Session) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "next", Input: input})
			return err
		},
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarted=%t", name, restarted), func(t *testing.T) {
				t.Parallel()
				fixture := newOwedNewsFixture(t)
				r := restoreOwedNewsRoot(t, fixture, nil)
				if _, err := r.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
					t.Fatalf("stop: %v", err)
				}
				if restarted {
					r = restoreOwedNewsRoot(t, killedProcess(t, fixture), nil)
				}
				r.serveWakes(t)
				if r.told.Load() != 0 {
					t.Fatal("a stopped conversation woke its delegate")
				}
				if err := speak(r.Session); err != nil {
					t.Fatalf("%s after the stop: %v", name, err)
				}
				r.requireTold(t)
			})
		}
	}
}

// A goal keeps one input going for as long as it runs. News for a delegate goes
// out between its turns and doesn't wait for the goal to end.
func TestNewsOwedToADelegateGoesOutWhileAGoalRuns(t *testing.T) {
	t.Parallel()
	fixture := newOwedNewsFixture(t)
	startsInGoal := -1
	r := restoreOwedNewsRoot(t, fixture, func(call int) (llm.Response, error) {
		if call == 2 {
			startsInGoal = attentionRunStarts(t, fixture)
			return agenttest.ToolCallResponse(updateGoalCall("g1", "complete")), nil
		}
		return agenttest.FinalResponse("noted"), nil
	})
	r.getOrCreateGoalStore().Set("keep going", time.Now())
	if _, err := r.ProcessInput(tripwireCtx(t), "begin", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if startsInGoal != 1 {
		t.Fatalf("delegate runs started for the news while the goal ran = %d, want 1", startsInGoal)
	}
	r.requireTold(t)
}

// runHeldTurn runs a person's turn while the delegate stays in its model call,
// and returns the ends that turn announced.
func (r *owedNewsRoot) runHeldTurn(t *testing.T, wokenBefore bool) []events.SessionEndData {
	t.Helper()
	r.holdDelegate = make(chan struct{})
	collect := drainEvents(r.Session)
	if wokenBefore {
		r.serveWakes(t)
	}
	if _, err := r.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	close(r.holdDelegate)
	r.waitForDelegate(t)
	r.Close()
	var ends []events.SessionEndData
	for _, ev := range collect() {
		if end, ok := ev.Data.(events.SessionEndData); ok && end.Reason == "input_complete" {
			ends = append(ends, end)
		}
	}
	return ends
}

// The turn behind which a delegate's news goes out still announces its own end.
func TestTurnThatWakesADelegateAnnouncesItsEnd(t *testing.T) {
	t.Parallel()
	r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil)
	if ends := r.runHeldTurn(t, false); len(ends) != 1 {
		t.Fatalf("the person's turn announced %d ends, want 1", len(ends))
	}
}

// A conversation at rest reads idle while its delegate works on news it was
// woken for: that work is the delegate's to show, and nothing would correct the
// conversation's state when it ends.
func TestTurnThatEndsWhileAWokenDelegateWorksReadsIdle(t *testing.T) {
	t.Parallel()
	for _, wokenBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("woken before the turn=%t", wokenBefore), func(t *testing.T) {
			t.Parallel()
			ends := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil).runHeldTurn(t, wokenBefore)
			if len(ends) == 0 || ends[0].State != string(SessionIdle) {
				t.Fatalf("the person's turn announced the ends %+v, want one in state %q", ends, SessionIdle)
			}
		})
	}
}

// A stopped conversation that holds its delegate's news back reads idle: nothing
// moves it before the person does.
func TestStoppedConversationHoldingADelegatesNewsReadsIdle(t *testing.T) {
	t.Parallel()
	fixture := newOwedNewsFixture(t)
	r := restoreOwedNewsRoot(t, fixture, nil)
	if got := r.WireState(); got != string(SessionProcessing) {
		t.Fatalf("a conversation about to wake its delegate reads %q, want %q", got, SessionProcessing)
	}
	if _, err := r.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := r.WireState(); got != string(SessionIdle) {
		t.Errorf("after the stop the conversation reads %q, want %q", got, SessionIdle)
	}
	if got := restoreOwedNewsRoot(t, killedProcess(t, fixture), nil).WireState(); got != string(SessionIdle) {
		t.Errorf("after a restart the stopped conversation reads %q, want %q", got, SessionIdle)
	}
}

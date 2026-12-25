package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// ownTimerAdapter answers every delegate turn. A queued job_watch create is
// asked for first; every other request ends the turn, or fails with fail while
// that is set.
type ownTimerAdapter struct {
	mu       sync.Mutex
	watch    string
	fail     error
	gate     chan struct{}
	requests int
}

func (a *ownTimerAdapter) Name() string { return "openai" }

func (a *ownTimerAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests++
	watch, fail, gate := a.watch, a.fail, a.gate
	a.watch = ""
	a.mu.Unlock()
	response := agenttest.FinalResponse("done")
	if watch != "" {
		response = agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_watch", Name: "job_watch", Arguments: json.RawMessage(watch)})
	} else {
		if gate != nil {
			<-gate
		}
		if fail != nil {
			return llm.Response{}, fail
		}
	}
	response.Provider, response.Model = a.Name(), req.Model
	return response, nil
}

func (a *ownTimerAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// failTurns makes every turn fail with err; nil lets turns end again.
func (a *ownTimerAdapter) failTurns(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fail = err
}

func (a *ownTimerAdapter) requestCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests
}

// holdTurns makes every turn wait before it ends, until the returned func runs.
func (a *ownTimerAdapter) holdTurns(t *testing.T) func() {
	t.Helper()
	gate := make(chan struct{})
	open := sync.OnceFunc(func() {
		a.mu.Lock()
		a.gate = nil
		a.mu.Unlock()
		close(gate)
	})
	a.mu.Lock()
	a.gate = gate
	a.mu.Unlock()
	t.Cleanup(open)
	return open
}

// ownTimerFixture is a served root whose clock only the test moves, with the
// idle release working as in production.
type ownTimerFixture struct {
	root    *Session
	clock   *agenttest.FakeClock
	adapter *ownTimerAdapter
}

func newOwnTimerFixture(t *testing.T) *ownTimerFixture {
	t.Helper()
	workspace := t.TempDir()
	f := &ownTimerFixture{clock: agenttest.NewFakeClock(), adapter: &ownTimerAdapter{}}
	client := llm.NewClient()
	client.Register(f.adapter)
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            f.clock,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.root = root
	t.Cleanup(root.Close)
	serveSupervisionRootWakes(t, root)
	return f
}

func (f *ownTimerFixture) limitRetained(limit int) {
	tree := f.root.delegateController
	tree.mu.Lock()
	defer tree.mu.Unlock()
	tree.maxRetainedTerminal = limit
}

// start starts a delegate whose first turn creates watch, if any.
func (f *ownTimerFixture) start(t *testing.T, watch string) delegateResult {
	t.Helper()
	f.adapter.mu.Lock()
	f.adapter.watch = watch
	f.adapter.mu.Unlock()
	result := f.root.createDelegate(t.Context(), delegateArgs{Task: "rest"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	return result
}

// rest starts a delegate and waits until it is at rest.
func (f *ownTimerFixture) rest(t *testing.T, watch string) delegateResult {
	t.Helper()
	result := f.start(t, watch)
	f.awaitRest(t, result)
	return result
}

// awaitRest waits until the delegate has settled and its idle release is armed.
func (f *ownTimerFixture) awaitRest(t *testing.T, d delegateResult) {
	t.Helper()
	waitForStableSupervisionRun(t, f.root, d.ChildSessionID)
	tree := f.root.delegateController
	testwait.Until(t, "the idle release to be armed", func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.idleReleaseTimers[d.DelegateID].timer != nil
	})
}

// spawnAtRest spawns a script's agent whose first turn creates watch, if any,
// and waits until it is at rest.
func (f *ownTimerFixture) spawnAtRest(t *testing.T, watch string) delegateResult {
	t.Helper()
	f.adapter.mu.Lock()
	f.adapter.watch = watch
	f.adapter.mu.Unlock()
	spawned, err := f.root.codeAgents.Spawn(t.Context(), t.Context(), "outer", "cell", codemode.BridgeAgentRunRequest{Prompt: "rest"})
	if err != nil {
		t.Fatal(err)
	}
	child, ok := f.root.delegateController.childSessionIDFor(spawned.ID)
	if !ok {
		t.Fatal("the spawned agent has no session")
	}
	d := delegateResult{DelegateID: spawned.ID, ChildSessionID: child}
	f.awaitRest(t, d)
	return d
}

func (f *ownTimerFixture) resident(d delegateResult) bool {
	return f.root.delegateController.residentDelegateRuntime(d.DelegateID) != nil
}

// passGrace moves the clock past one idle-release window and waits for the
// release that window runs to have decided.
func (f *ownTimerFixture) passGrace() {
	f.clock.Advance(delegateIdleReleaseDelayDefault)
	f.clock.Drain()
}

func (f *ownTimerFixture) awaitReleased(t *testing.T, d delegateResult) {
	t.Helper()
	testwait.Until(t, "the resting runtime to be released", func() bool { return !f.resident(d) })
}

// awaitStopped waits until no admitted Stop covers the delegate: a release
// refuses until then.
func (f *ownTimerFixture) awaitStopped(t *testing.T, d delegateResult) {
	t.Helper()
	testwait.Until(t, "the stop to complete", func() bool {
		return !f.root.delegateController.stopPending(d.DelegateID)
	})
}

func (f *ownTimerFixture) stop(t *testing.T, d delegateResult) {
	t.Helper()
	if _, err := stopDelegate(t.Context(), f.root, d.DelegateID, 0); err != nil {
		t.Fatal(err)
	}
}

func TestDelegateOwnTimer_FiresThroughTheIdleRelease(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		watch string
		fires int
	}{
		{name: "after", watch: `{"operation":"create","after_seconds":60}`, fires: 1},
		{name: "repeat", watch: `{"operation":"create","repeat_seconds":60}`, fires: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.rest(t, tt.watch)
			settled := f.adapter.requestCount()
			for fire := 1; fire <= tt.fires; fire++ {
				f.passGrace()
				if !f.resident(d) {
					t.Fatalf("the idle release took the runtime before fire %d", fire)
				}
				f.passGrace()
				testwait.Until(t, fmt.Sprintf("fire %d to wake the delegate", fire), func() bool {
					return f.adapter.requestCount() == settled+fire
				})
				f.awaitRest(t, d)
			}
		})
	}
}

func TestDelegateOwnTimer_LastFireFreesTheRuntime(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.rest(t, `{"operation":"create","after_seconds":60}`)
	settled := f.adapter.requestCount()
	f.passGrace()
	f.passGrace()
	testwait.Until(t, "the timer to wake the delegate", func() bool { return f.adapter.requestCount() > settled })
	f.awaitRest(t, d)

	f.passGrace()

	f.awaitReleased(t, d)
}

// The last fire's notice must be visible to a release before the timer stops
// holding the runtime.
func TestDelegateOwnTimer_HoldsUntilTheLastNoticeIsQueued(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.rest(t, `{"operation":"create","after_seconds":60}`)
	tree := f.root.delegateController
	jm := tree.residentDelegateRuntime(d.DelegateID).jobManager
	type decision struct {
		claimed   bool
		retryable bool
		err       error
	}
	decided := make(chan decision, 1)
	enqueue := jm.enqueue
	jm.enqueue = func(n jobNotification) {
		claim, retryable, err := tree.ClaimIdleRuntimeRelease(d.DelegateID)
		if claim != nil {
			_ = tree.AbortRuntimeReclamation(claim)
		}
		decided <- decision{claimed: claim != nil, retryable: retryable, err: err}
		enqueue(n)
	}

	f.clock.Advance(time.Minute)

	if got := <-decided; got.claimed || !got.retryable || got.err != nil {
		t.Fatalf("release decided between the last fire and its notice = %+v, want a retryable refusal", got)
	}
}

func TestDelegateOwnTimer_CapacityTakesAnotherRestingDelegate(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.limitRetained(2)
	timed := f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	f.clock.Advance(time.Second)
	plain := f.rest(t, "")

	f.rest(t, "")

	if !f.resident(timed) {
		t.Fatal("capacity reclamation took the runtime that holds an armed timer")
	}
	if f.resident(plain) {
		t.Fatal("capacity reclamation left the other resting runtime")
	}
}

func TestDelegateOwnTimer_FullOfTimersRefusesAStartUntilOneEnds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		end  func(*testing.T, *ownTimerFixture, delegateResult)
	}{
		{name: "fired", end: func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			settled := f.adapter.requestCount()
			f.passGrace()
			f.passGrace()
			testwait.Until(t, "the timer to wake the delegate", func() bool { return f.adapter.requestCount() > settled })
			f.awaitRest(t, d)
		}},
		{name: "cleared", end: func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
			for _, watch := range runtime.jobManager.watchListToolResult().Watches {
				if _, err := jobWatchToolWithContext(t.Context(), runtime, map[string]any{"operation": "clear", "watch_id": watch.WatchID}, 4096); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "stopped", end: func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if _, err := stopDelegate(t.Context(), f.root, d.DelegateID, 1000); err != nil {
				t.Fatal(err)
			}
			f.awaitStopped(t, d)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			f.limitRetained(1)
			timed := f.rest(t, `{"operation":"create","after_seconds":60}`)

			if refused := f.root.createDelegate(t.Context(), delegateArgs{Task: "no place"}); refused.Err == nil {
				t.Fatal("a start was admitted while an armed timer held the only place")
			}
			if !f.resident(timed) {
				t.Fatal("the refused start released the runtime with the armed timer")
			}

			tt.end(t, f, timed)
			f.rest(t, "")
			if f.resident(timed) {
				t.Fatal("the admitted start did not take the freed place")
			}
		})
	}
}

func TestDelegateOwnTimer_OtherWatchesDoNotHoldTheRuntime(t *testing.T) {
	t.Parallel()
	t.Run("own event watch", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, `{"operation":"create","source":"self","events":["job.notification"]}`)
		if watches := f.root.delegateController.residentDelegateRuntime(d.DelegateID).jobManager.watchListToolResult().Watches; len(watches) != 1 {
			t.Fatalf("the delegate armed %d watches, want 1", len(watches))
		}
		f.passGrace()
		f.awaitReleased(t, d)
	})
	t.Run("parent watch", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		open := f.adapter.holdTurns(t)
		d := f.start(t, "")
		if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
			"operation": "create", "source": d.DelegateID, "events": []any{"assistant.tool"},
		}, 4096); err != nil {
			t.Fatal(err)
		}
		open()
		f.awaitRest(t, d)
		f.passGrace()
		f.awaitReleased(t, d)
	})
}

// A resting parent's release would take its child's runtime with it.
func TestDelegateOwnTimer_HoldsTheSubtreeAboveIt(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 2)
	c.maxRetainedTerminal = 3
	at := func(second int64) time.Time { return time.Unix(second, 0).UTC() }
	timed := newQueuePersistTestSession(t, t.TempDir())
	seedDelegateReclaimRuntime(t, c, "dlg_parent", "", at(1), true, false)
	seedDelegateReclaimRuntimeSession(t, c, "dlg_timed", "dlg_parent", at(2), true, false, timed)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", at(3), true, false)
	if _, err := timed.jobManager.configureWatch(watchArgs{Operation: "create", Source: "self", Target: runtimeMessageAliasCaller, RepeatSeconds: 60}); err != nil {
		t.Fatal(err)
	}

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatal(err)
	}
	if got := reclamationRootIDs(claim); len(got) != 1 || got[0] != "dlg_free" {
		t.Fatalf("claimed subtrees = %v, want only the one without a timer", got)
	}
}

func TestDelegateOwnTimer_StopEndsIt(t *testing.T) {
	t.Parallel()
	const repeat = `{"operation":"create","repeat_seconds":60}`
	arm := func(t *testing.T, jm *jobManager) {
		t.Helper()
		if _, err := jm.configureWatch(watchArgs{Operation: "create", Source: "self", Target: runtimeMessageAliasCaller, RepeatSeconds: 60}); err != nil {
			t.Error(err)
		}
	}
	startNotificationTurn := func(t *testing.T, f *ownTimerFixture, d delegateResult) *subagent {
		t.Helper()
		sub := f.root.subagents.get(d.ChildSessionID)
		settled := f.adapter.requestCount()
		enqueueCompletedJobNotification(t, sub.sess, "job_before_stop")
		if !f.root.driveSubagentNotificationTurn(sub) {
			t.Fatal("the notification turn did not start")
		}
		testwait.Until(t, "the notification turn to call the model", func() bool { return f.adapter.requestCount() > settled })
		return sub
	}
	requireEnded := func(t *testing.T, f *ownTimerFixture, d delegateResult) {
		t.Helper()
		f.awaitStopped(t, d)
		f.awaitRest(t, d)
		settled := f.adapter.requestCount()
		if runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID); runtime != nil {
			if watches := runtime.jobManager.watchListToolResult().Watches; len(watches) != 0 {
				t.Fatalf("the stopped delegate still has %d armed watches", len(watches))
			}
		}
		f.clock.Advance(3 * time.Minute)
		f.clock.Drain()
		if got := f.adapter.requestCount(); got != settled {
			t.Fatalf("the stopped delegate took %d more turns", got-settled)
		}
	}
	t.Run("job_stop at rest", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, repeat)
		f.stop(t, d)
		requireEnded(t, f, d)
	})
	t.Run("user stop at rest", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, repeat)
		outcome, err := f.root.StopDelegateRun(d.DelegateID)
		if err != nil || outcome != appwire.DelegateStopNotRunning {
			t.Fatalf("stop of a resting delegate = %q, %v", outcome, err)
		}
		requireEnded(t, f, d)
	})
	// The timer lands after the Stop was admitted, as one from a tool call
	// already in flight does.
	for name, stop := range map[string]func(*testing.T, *ownTimerFixture, delegateResult){
		"job_stop while running": func(t *testing.T, f *ownTimerFixture, d delegateResult) { f.stop(t, d) },
		"user stop while running": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if outcome, err := f.root.StopDelegateRun(d.DelegateID); err != nil || outcome != appwire.DelegateStopStopping {
				t.Fatalf("stop of a running delegate = %q, %v", outcome, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			open := f.adapter.holdTurns(t)
			d := f.start(t, "")
			testwait.Until(t, "the delegate's turn to start", func() bool { return f.adapter.requestCount() == 1 })
			stop(t, f, d)
			arm(t, f.root.subagents.get(d.ChildSessionID).sess.jobManager)
			open()
			requireEnded(t, f, d)
		})
		t.Run(name+" a notification turn", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.rest(t, "")
			open := f.adapter.holdTurns(t)
			sub := startNotificationTurn(t, f, d)
			stop(t, f, d)
			arm(t, sub.sess.jobManager)
			open()
			requireEnded(t, f, d)
		})
	}
	for name, stop := range map[string]func(*testing.T, *ownTimerFixture, delegateResult){
		"script stop": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if _, err := f.root.codeAgents.Stop(t.Context(), d.DelegateID); err != nil {
				t.Error(err)
			}
		},
		"cell teardown": func(t *testing.T, f *ownTimerFixture, _ delegateResult) {
			f.root.codeAgents.TeardownCell(t.Context(), "cell")
		},
	} {
		t.Run(name+" at rest", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, repeat)
			stop(t, f, d)
			requireEnded(t, f, d)
			f.awaitReleased(t, d)
		})
		t.Run(name+" while running a notification turn", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, "")
			open := f.adapter.holdTurns(t)
			sub := startNotificationTurn(t, f, d)
			stop(t, f, d)
			arm(t, sub.sess.jobManager)
			open()
			requireEnded(t, f, d)
			f.awaitReleased(t, d)
		})
	}
	// The turn arms its timer and ends while the Stop is still recording the
	// end of an earlier one.
	t.Run("user stop overtaken by the end of a notification turn", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, repeat)
		open := f.adapter.holdTurns(t)
		sub := startNotificationTurn(t, f, d)
		jm := sub.sess.jobManager
		appendEvents := jm.appendEvents
		overtaken := new(atomic.Bool)
		jm.appendEvents = func(batch []jobstore.Event) error {
			if overtaken.CompareAndSwap(false, true) {
				arm(t, jm)
				open()
				testwait.Until(t, "the notification turn to end", func() bool { return !driving(sub) })
			}
			return appendEvents(batch)
		}
		if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
			t.Fatal(err)
		}
		if !overtaken.Load() {
			t.Fatal("the stop recorded no end")
		}
		requireEnded(t, f, d)
	})
}

// scriptStops are the two ways a script stops an agent it holds.
var scriptStops = map[string]func(context.Context, *ownTimerFixture, delegateResult) error{
	"script stop": func(ctx context.Context, f *ownTimerFixture, d delegateResult) error {
		_, err := f.root.codeAgents.Stop(ctx, d.DelegateID)
		return err
	},
	"cell teardown": func(ctx context.Context, f *ownTimerFixture, _ delegateResult) error {
		f.root.codeAgents.TeardownCell(ctx, "cell")
		return nil
	},
}

// fireTimer moves the clock to the agent's next timer tick and waits until the
// run it begins calls the model.
func (f *ownTimerFixture) fireTimer(t *testing.T) {
	t.Helper()
	settled := f.adapter.requestCount()
	f.clock.Advance(time.Minute)
	testwait.Until(t, "the timer to begin a run", func() bool { return f.adapter.requestCount() > settled })
}

// message sends the agent a message, as its parent does.
func (f *ownTimerFixture) message(t *testing.T, d delegateResult) {
	t.Helper()
	if sent := (delegateRuntime{owner: f.root}).send(t.Context(), d.DelegateID, "go on", 0); sent.result.Err != nil {
		t.Fatal(sent.result.Err)
	}
}

func (f *ownTimerFixture) stopThroughHeldRun(t *testing.T, d delegateResult, stop func(context.Context, *ownTimerFixture, delegateResult) error, open func()) {
	t.Helper()
	stopped := make(chan error, 1)
	go func() { stopped <- stop(t.Context(), f, d) }()
	testwait.Until(t, "the stop to be admitted or answered", func() bool {
		return len(stopped) != 0 || f.root.delegateController.stopPending(d.DelegateID)
	})
	open()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestDelegateOwnTimer_ScriptStopReachesTheRunItsTimerBegan(t *testing.T) {
	t.Parallel()
	for name, stop := range scriptStops {
		for _, running := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/running=%t", name, running), func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
				open := func() {}
				if running {
					open = f.adapter.holdTurns(t)
				}
				f.fireTimer(t)
				if !running {
					f.awaitRest(t, d)
				}

				f.stopThroughHeldRun(t, d, stop, open)

				f.awaitStopped(t, d)
				f.awaitRest(t, d)
				generation := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).Generation
				if f.root.delegateController.residentDelegateRuntime(d.DelegateID).holdsRuntimeForOwnTimer() {
					t.Fatal("the stopped agent still has an armed timer")
				}
				f.clock.Advance(time.Hour)
				f.clock.Drain()
				f.awaitReleased(t, d)
				if got := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).Generation; got != generation {
					t.Fatalf("the stopped agent started %d more runs", got-generation)
				}
			})
		}
	}
}

// A message is a newer request than the script's hold on the agent, so the
// script's stop leaves the agent and its timer to it.
func TestDelegateOwnTimer_ScriptStopSparesAnAgentMessagedSince(t *testing.T) {
	t.Parallel()
	for name, stop := range scriptStops {
		for began, begin := range map[string]func(*testing.T, *ownTimerFixture, delegateResult) func(){
			"by a message": func(t *testing.T, f *ownTimerFixture, d delegateResult) func() {
				open := f.adapter.holdTurns(t)
				settled := f.adapter.requestCount()
				f.message(t, d)
				testwait.Until(t, "the message to begin a run", func() bool { return f.adapter.requestCount() > settled })
				return open
			},
			"by the timer after a message": func(t *testing.T, f *ownTimerFixture, d delegateResult) func() {
				f.message(t, d)
				f.awaitRest(t, d)
				open := f.adapter.holdTurns(t)
				f.fireTimer(t)
				return open
			},
			"by the timer and then messaged": func(t *testing.T, f *ownTimerFixture, d delegateResult) func() {
				open := f.adapter.holdTurns(t)
				f.fireTimer(t)
				f.message(t, d)
				return open
			},
		} {
			t.Run(name+"/run begun "+began, func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
				open := begin(t, f, d)

				f.stopThroughHeldRun(t, d, stop, open)

				f.awaitRest(t, d)
				if outcome := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).LatestOutcome; outcome == nil || outcome.Status != delegatestore.OutcomeCompleted {
					t.Fatalf("the newer run ended as %+v, want completed", outcome)
				}
				f.fireTimer(t)
			})
		}
	}
}

// stopBeforeCommit stops the agent while its next start is reserved and not yet
// committed. The returned hook runs there and holds the start until the stop is
// admitted or answered; wait then returns the stop's answer.
func (f *ownTimerFixture) stopBeforeCommit(t *testing.T, d delegateResult, stop func(context.Context, *ownTimerFixture, delegateResult) error) (hook func(), wait func() error) {
	t.Helper()
	answered := make(chan struct{})
	var answer error
	hook = sync.OnceFunc(func() {
		tree := f.root.delegateController
		tree.mu.Lock()
		reserved := tree.reservationForDelegateLocked(d.DelegateID) != nil
		tree.mu.Unlock()
		if !reserved {
			t.Error("the start is not reserved when the stop arrives")
		}
		go func() {
			defer close(answered)
			answer = stop(t.Context(), f, d)
		}()
		testwait.Until(t, "the stop to be admitted or answered", func() bool {
			return channelClosed(answered) || tree.stopPending(d.DelegateID)
		})
	})
	return hook, func() error {
		<-answered
		return answer
	}
}

// A message that has reserved its run is already a newer request than the
// script's hold, whatever ran in between.
func TestDelegateOwnTimer_ScriptStopSparesAReservedMessage(t *testing.T) {
	t.Parallel()
	for name, stop := range scriptStops {
		for _, timerRan := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/timer ran=%t", name, timerRan), func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
				if timerRan {
					f.fireTimer(t)
					f.awaitRest(t, d)
				}
				before := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).Generation
				hook, wait := f.stopBeforeCommit(t, d, stop)
				updateSessionTestConfig(f.root, func(cfg *testConfig) {
					cfg.delegateSendStartClaimed = func(string) { hook() }
				})

				f.message(t, d)

				if err := wait(); err != nil {
					t.Fatal(err)
				}
				f.awaitRest(t, d)
				after := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID)
				if after.Generation != before+1 || after.LatestOutcome == nil || after.LatestOutcome.Status != delegatestore.OutcomeCompleted {
					t.Fatalf("after the stop: run %d ended as %+v, want run %d completed", after.Generation, after.LatestOutcome, before+1)
				}
				f.fireTimer(t)
			})
		}
	}
}

// A run the agent's own timer has only reserved does not outrank the stop.
func TestDelegateOwnTimer_ScriptStopCancelsAReservedTimerRun(t *testing.T) {
	t.Parallel()
	for name, stop := range scriptStops {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
			before := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).Generation
			hook, wait := f.stopBeforeCommit(t, d, stop)
			updateSessionTestConfig(f.root, func(cfg *testConfig) {
				cfg.delegateAttentionCommitStartFault = func() error { hook(); return nil }
			})

			f.clock.Advance(time.Minute)

			if err := wait(); err != nil {
				t.Fatal(err)
			}
			f.awaitStopped(t, d)
			if f.root.delegateController.residentDelegateRuntime(d.DelegateID).holdsRuntimeForOwnTimer() {
				t.Fatal("the stopped agent still has an armed timer")
			}
			f.clock.Advance(time.Hour)
			f.clock.Drain()
			if got := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).Generation; got != before {
				t.Fatalf("the stopped agent started %d more runs", got-before)
			}
		})
	}
}

// reports lists the runs whose report the root holds in its history or is still
// owed.
func (f *ownTimerFixture) reports(t *testing.T, d delegateResult) map[uint64]bool {
	t.Helper()
	runs := make(map[uint64]bool)
	aggregate := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID)
	for _, owed := range aggregate.PendingDeliveries {
		runs[owed.Generation] = true
	}
	f.root.mu.Lock()
	defer f.root.mu.Unlock()
	for run := uint64(1); run <= aggregate.Generation; run++ {
		id := delegateAttentionID(delegateDeliveryID(d.DelegateID, run))
		if slices.ContainsFunc(f.root.history, func(turn schema.Turn) bool { return turn.AttentionID == id }) {
			runs[run] = true
		}
	}
	return runs
}

// holdRootTurn makes the root read as mid-turn, as it is while its script runs,
// until the returned func runs. Nothing wakes it meanwhile.
func (f *ownTimerFixture) holdRootTurn() func() {
	f.root.SetNotifyFunc(func() {})
	f.root.mu.Lock()
	defer f.root.mu.Unlock()
	was := f.root.state
	f.root.state = SessionProcessing
	return func() {
		f.root.mu.Lock()
		defer f.root.mu.Unlock()
		f.root.state = was
	}
}

// The run a script's stop ends has nobody left to report to; one that ended by
// itself before the stop still reports.
func TestDelegateOwnTimer_ScriptStopSilencesOnlyTheRunItEnds(t *testing.T) {
	t.Parallel()
	for name, stop := range scriptStops {
		t.Run(name+"/run in progress", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
			open := f.adapter.holdTurns(t)
			f.fireTimer(t)

			f.stopThroughHeldRun(t, d, stop, open)

			f.awaitRest(t, d)
			if got := f.reports(t, d); got[2] {
				t.Fatalf("reports of runs %v reached the parent, want none of run 2", got)
			}
		})
		t.Run(name+"/run finished and not yet announced", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
			finished, announce := make(chan struct{}), make(chan struct{})
			var once sync.Once
			agent := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
			updateSessionTestConfig(agent, func(cfg *testConfig) {
				cfg.subagentBeforeGenerationAnnounced = func(*subagent) {
					once.Do(func() {
						close(finished)
						<-announce
					})
				}
			})
			open := sync.OnceFunc(func() { close(announce) })
			t.Cleanup(open)
			f.fireTimer(t)
			<-finished

			stopped := make(chan error, 1)
			go func() { stopped <- stop(t.Context(), f, d) }()
			testwait.Until(t, "the stop to end the agent's timer", func() bool {
				return !agent.holdsRuntimeForOwnTimer()
			})
			open()
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}

			f.awaitRest(t, d)
			if got := f.reports(t, d); !got[2] {
				t.Fatalf("reports of runs %v reached the parent, want run 2", got)
			}
		})
		t.Run(name+"/run in progress behind an earlier report", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
			endTurn := f.holdRootTurn()
			f.fireTimer(t)
			f.awaitRest(t, d)
			open := f.adapter.holdTurns(t)
			f.fireTimer(t)

			f.stopThroughHeldRun(t, d, stop, open)

			f.awaitRest(t, d)
			if owed := delegateAggregateSnapshot(t, f.root.delegateController, d.DelegateID).PendingDeliveries; len(owed) == 0 || owed[0].Generation != 2 {
				t.Fatalf("deliveries owed to the working parent = %+v, want run 2 first", owed)
			}
			endTurn()
			if err := f.root.flushPendingDelegateDeliveries(); err != nil {
				t.Fatal(err)
			}
			if got := f.reports(t, d); !got[2] || got[3] {
				t.Fatalf("reports of runs %v reached the parent, want run 2 and not run 3", got)
			}
		})
	}
}

// Only a message that was accepted, or still may be, outranks the script's hold.
func TestDelegateOwnTimer_ScriptStopWeighsAnOpenMessage(t *testing.T) {
	t.Parallel()
	for name, stop := range scriptStops {
		for _, givenBack := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/given back=%t", name, givenBack), func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				d := f.spawnAtRest(t, `{"operation":"create","repeat_seconds":60}`)
				open := f.adapter.holdTurns(t)
				f.fireTimer(t)
				tree := f.root.delegateController
				actor, err := f.root.delegateActor(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				claim, err := tree.BeginSteerPersistence(actor, d.DelegateID)
				if err != nil {
					t.Fatal(err)
				}
				giveBack := sync.OnceFunc(func() {
					if err := tree.AbortSteerPersistence(claim); err != nil {
						t.Error(err)
					}
				})
				t.Cleanup(giveBack)
				if givenBack {
					giveBack()
				}

				f.stopThroughHeldRun(t, d, stop, open)

				giveBack()
				f.awaitRest(t, d)
				want := delegatestore.OutcomeCompleted
				if givenBack {
					want = delegatestore.OutcomeStopped
				}
				if outcome := delegateAggregateSnapshot(t, tree, d.DelegateID).LatestOutcome; outcome == nil || outcome.Status != want {
					t.Fatalf("run 2 ended as %+v, want %q", outcome, want)
				}
				if armed := tree.residentDelegateRuntime(d.DelegateID).holdsRuntimeForOwnTimer(); armed == givenBack {
					t.Fatalf("the agent's timer is armed = %t, want %t", armed, !givenBack)
				}
			})
		}
	}
}

// No automatic turn follows a run that failed for good, so a timer of the
// delegate could never wake it and must not keep its runtime.
func TestDelegateOwnTimer_FatalRunEndsIt(t *testing.T) {
	t.Parallel()
	const repeat = `{"operation":"create","repeat_seconds":60}`
	fatal := llm.ErrorFromHTTPStatus("openai", 403, "refused", nil, nil)
	for _, tt := range []struct {
		name string
		fail func(*testing.T, *ownTimerFixture) delegateResult
	}{
		{name: "run", fail: func(t *testing.T, f *ownTimerFixture) delegateResult {
			f.adapter.failTurns(fatal)
			return f.rest(t, repeat)
		}},
		{name: "notification turn", fail: func(t *testing.T, f *ownTimerFixture) delegateResult {
			d := f.rest(t, repeat)
			f.adapter.failTurns(fatal)
			sub := f.root.subagents.get(d.ChildSessionID)
			enqueueCompletedJobNotification(t, sub.sess, "job_before_failure")
			if !f.root.driveSubagentNotificationTurn(sub) {
				t.Fatal("the notification turn did not start")
			}
			testwait.Until(t, "the notification turn to end", func() bool { return !driving(sub) })
			return d
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := tt.fail(t, f)
			runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
			if !f.root.subagents.get(d.ChildSessionID).fatalRunGatedSnapshot() {
				t.Fatal("the failure did not gate the delegate")
			}
			if watches := runtime.jobManager.watchListToolResult().Watches; len(watches) != 0 || runtime.holdsRuntimeForOwnTimer() {
				t.Fatalf("the failed delegate has %d armed watches", len(watches))
			}

			f.passGrace()
			f.awaitReleased(t, d)

			f.adapter.failTurns(nil)
			settled := f.adapter.requestCount()
			if outcome := (delegateRuntime{owner: f.root}).send(t.Context(), d.DelegateID, "go on", 0); outcome.result.Err != nil {
				t.Fatal(outcome.result.Err)
			}
			f.awaitRest(t, d)
			if f.adapter.requestCount() == settled {
				t.Fatal("the message started no turn")
			}
		})
	}
}

func TestDelegateOwnTimer_OutlivesAnExhaustedBudget(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.root.cfg.MaxToolRoundsPerInput = 1
	d := f.rest(t, `{"operation":"create","after_seconds":60}`)
	sub := f.root.subagents.get(d.ChildSessionID)
	sub.mu.Lock()
	status := sub.status
	sub.mu.Unlock()
	if status != SubagentExhausted {
		t.Fatalf("run status = %s, want it out of budget", status)
	}
	settled := f.adapter.requestCount()

	f.clock.Advance(time.Minute)

	testwait.Until(t, "the timer to wake the delegate", func() bool { return f.adapter.requestCount() > settled })
}

func TestDelegateOwnTimer_OutlivesTheCellThatAwaitedItsAgent(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.spawnAtRest(t, `{"operation":"create","after_seconds":60}`)
	if _, err := f.root.codeAgents.Wait(t.Context(), d.DelegateID); err != nil {
		t.Fatal(err)
	}
	f.root.codeAgents.TeardownCell(t.Context(), "cell")
	settled := f.adapter.requestCount()

	f.clock.Advance(time.Minute)

	testwait.Until(t, "the timer to wake the agent", func() bool { return f.adapter.requestCount() > settled })
}

func TestDelegateOwnTimer_ParentCloseEndsIt(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	settled := f.adapter.requestCount()

	f.root.Close()

	f.clock.Advance(3 * time.Minute)
	f.clock.Drain()
	if got := f.adapter.requestCount(); got != settled {
		t.Fatalf("the closed tree took %d more delegate turns", got-settled)
	}
}

// An armed timer keeps the runtime; it does not make the delegate read as
// running.
func TestDelegateOwnTimer_DoesNotReadAsRunning(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	if f.root.hasWorkingSubagent() {
		t.Fatal("a resting delegate with a timer reads as working")
	}
	summary, err := f.root.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: encodeRef("", f.root.ID())})
	if err != nil {
		t.Fatal(err)
	}
	if want := (appwire.SessionActivityCounts{Known: true, Total: 1, Completed: 1}); summary.Delegates != want {
		t.Fatalf("delegate counts = %+v, want %+v", summary.Delegates, want)
	}
}

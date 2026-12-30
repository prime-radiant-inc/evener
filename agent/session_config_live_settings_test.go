package agent

import (
	"context"
	"errors"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// A person may change a live setting while a turn runs. Each case starts the
// change where nothing orders it against the turn's read of the config, so under
// the race detector the pair fails if the read is unguarded. The cases are not
// parallel: the detector blames a race on whichever tests are running.
func TestLiveSettingsMayChangeWhileATurnReadsTheConfig(t *testing.T) {
	settings := map[string]func(*Session) error{
		"effort":       func(s *Session) error { return s.SetReasoningEffort("high") },
		"vision model": func(s *Session) error { return s.SetVisionModel("off") },
	}
	// Each read runs change in the background at the point it is about to read.
	reads := map[string]func(t *testing.T, change func(*Session)){
		"escalation": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			change(s)
			s.escalationAllowed("exec_command", nil)
		},
		"reply options": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			change(s)
			s.canAwaitAnswer()
		},
		"artifact tool": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			// Checking for web search takes the session lock, which would order the
			// change after the read.
			s.profile = newOpenAICompatProfile("glm", "glm-4.6", 0)
			if s.profile.SupportsWebSearch() {
				t.Fatal("the fixture profile must not search the web")
			}
			change(s)
			newToolDeps(s)
		},
		"image replay": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			change(s)
			s.toolResultMediaReplayScope(registry.Resolved{}, true)
		},
		"continuation plan": func(t *testing.T, change func(*Session)) {
			client := llm.NewClient()
			client.Register(&agenttest.FakeAdapter{
				Provider: "openai",
				PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
					return phase4DIContinuationPlan(req), nil
				},
			})
			s := newPhase9ContinuationSession(t, t.TempDir(), client)
			t.Cleanup(s.Close)
			reached := false
			s.cfg.testOnly.responsesContinuationHistoryCurrentFunc = func(model.ContinuationReservation, []schema.Turn) bool {
				reached = true
				change(s)
				return true
			}
			req := llm.Request{Provider: "openai", Model: "gpt-5.4", Messages: []llm.Message{llm.System("system"), llm.User("hi")}}
			s.planResponsesContinuation(context.Background(), s.currentProfile(), s.priceRoundRoute(s.currentProfile(), req), req, nil, false, false)
			if !reached {
				t.Fatal("the plan ended before it chose an anchor")
			}
		},
		"delegate sandbox": func(t *testing.T, change func(*Session)) {
			dir := t.TempDir()
			// The session keeps the host facts it is built with, so the fake backend
			// has to be there from the start.
			s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
				testOnly: testConfig{sandboxProber: bwrapCapableProber(dir)},
			}))
			enabled := errors.New("the sandbox was resolved")
			s.cfg.testOnly.subagentPrepareFault = func(point string) error {
				switch point {
				case "sandbox_resolve":
					change(s)
				case "sandbox_enable":
					return enabled
				}
				return nil
			}
			_, _, err := s.prepareSubagentEnvironment("", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
			if !errors.Is(err, enabled) {
				t.Fatalf("prepare = %v, want it to resolve the sandbox", err)
			}
		},
	}
	for readName, read := range reads {
		for settingName, set := range settings {
			t.Run(readName+"/"+settingName, func(t *testing.T) {
				var changed sync.WaitGroup
				read(t, func(s *Session) {
					changed.Go(func() {
						if err := set(s); err != nil {
							t.Errorf("change the setting: %v", err)
						}
					})
				})
				changed.Wait()
			})
		}
	}
}

// The daemon installs the descendant callbacks on a live session, which may be
// restoring a delegate that inherits them.
func TestDescendantCallbacksMayBeInstalledDuringADelegateRestore(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	restored := make(chan struct{})
	var installs sync.WaitGroup
	installs.Go(func() {
		for {
			select {
			case <-restored:
				return
			default:
				root.setDescendantRecordedFunc(func(string, transcript.Record) {})
			}
		}
	})
	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	close(restored)
	installs.Wait()
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	sub.sess.discardRestoredCandidate()
}

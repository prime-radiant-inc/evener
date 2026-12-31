package agent

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// releasedWatchFixture is a root session with one settled, still resident
// delegate, and a subscriber that rereads the root's watch counts on every
// watches invalidation addressed to the root.
type releasedWatchFixture struct {
	root       *Session
	delegateID string
	runtime    *Session
	reads      chan appwire.SessionActivityCounts
	// consumed closes once the root's stream has ended and been read out.
	consumed chan struct{}
}

func newReleasedWatchFixture(t *testing.T, isolation string, watched bool) *releasedWatchFixture {
	t.Helper()
	workspace := t.TempDir()
	if isolation != "" {
		copyWorktreeBaseRepo(t, workspace)
	}
	// The delegate's turn waits for the watch, which only a running source takes,
	// and then fires it: a restore announces only the end of a silent watch.
	watchPlaced := make(chan struct{})
	placed := sync.OnceFunc(func() { close(watchPlaced) })
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		<-watchPlaced
		return agenttest.CommunicateResponse(true, "done")
	}))
	f := &releasedWatchFixture{reads: make(chan appwire.SessionActivityCounts, 64), consumed: make(chan struct{})}
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            agenttest.NewFakeClock(),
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
	root.SetDescendantEventFunc(f.observe)
	go func() {
		defer close(f.consumed)
		for event := range root.Events() {
			f.observe(event)
		}
	}()
	t.Cleanup(func() {
		placed()
		root.Close()
		<-f.consumed
	})

	result := root.createDelegate(t.Context(), delegateArgs{Task: "hold a watch", Isolation: isolation})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	f.delegateID = result.DelegateID
	if watched {
		f.watchDelegate(t)
	}
	placed()
	sub := root.subagents.get(result.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(idleReleaseFirstGenerationTripwire):
		t.Fatal("delegate runner did not finish")
	}
	f.runtime = sub.sess
	testwait.Until(t, "the delivered watch frame to settle", f.runtime.idleReleasePregatesClear)
	return f
}

func (f *releasedWatchFixture) observe(event events.SessionEvent) {
	change, ok := event.Data.(events.SessionActivityChangedData)
	if !ok || change.ThreadID != f.root.ID() || !slices.Contains(change.Resources, appwire.SessionActivityResourceWatches) {
		return
	}
	summary, err := f.root.ActivitySummary(context.Background(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err == nil {
		f.reads <- summary.Watches
	}
}

func (f *releasedWatchFixture) watchDelegate(t *testing.T) {
	t.Helper()
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": f.delegateID, "events": []any{"communicate"},
	}, 4096); err != nil {
		t.Fatal(err)
	}
	// The list establishes the sources, as opening the Watches view does.
	if state := f.onlyWatchState(t); state != appwire.SessionWatchStateArmed {
		t.Fatalf("watch state before the release = %q", state)
	}
	f.requireFreshCounts(t, appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1})
}

func (f *releasedWatchFixture) onlyWatchState(t *testing.T) appwire.SessionWatchState {
	t.Helper()
	page, err := f.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err != nil || !page.Page.Complete || len(page.Watches) != 1 {
		t.Fatalf("watches=%+v error=%v", page, err)
	}
	return page.Watches[0].State
}

// awaitCounts waits until the subscriber's latest read is want, then checks that
// a read made now, as a client opening the session makes it, agrees.
func (f *releasedWatchFixture) awaitCounts(t *testing.T, want appwire.SessionActivityCounts) {
	t.Helper()
	var last appwire.SessionActivityCounts
	for last != want {
		select {
		case last = <-f.reads:
		case <-time.After(idleReleaseFirstGenerationTripwire):
			t.Fatalf("subscriber still shows %+v, want %+v", last, want)
		}
	}
	f.requireFreshCounts(t, want)
}

func (f *releasedWatchFixture) requireFreshCounts(t *testing.T, want appwire.SessionActivityCounts) {
	t.Helper()
	fresh, err := f.root.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err != nil || fresh.Watches != want {
		t.Fatalf("fresh read=%+v error=%v, want %+v", fresh.Watches, err, want)
	}
}

func (f *releasedWatchFixture) manageLane(t *testing.T, operation string) {
	t.Helper()
	if _, err := f.root.reg.Get("manage_worktree").Exec(t.Context(), f.root.currentEnv(), map[string]any{"operation": operation, "id": f.delegateID}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionActivityWatchesFollowTheHoldersRuntime(t *testing.T) {
	t.Parallel()
	unproven := appwire.SessionActivityCounts{Total: 1}
	ended := appwire.SessionActivityCounts{Known: true, Total: 1, Completed: 1}
	for _, tt := range []struct {
		name      string
		isolation string
		release   func(*testing.T, *releasedWatchFixture)
		want      appwire.SessionActivityCounts
		state     appwire.SessionWatchState
		restores  bool
	}{
		{name: "idle", want: unproven, state: appwire.SessionWatchStateUnknown, restores: true, release: func(t *testing.T, f *releasedWatchFixture) {
			if !f.runtime.releaseIdleRuntimeAfterFinalize() {
				t.Fatal("idle release refused")
			}
		}},
		{name: "capacity", want: unproven, state: appwire.SessionWatchStateUnknown, restores: true, release: func(t *testing.T, f *releasedWatchFixture) {
			c := f.root.delegateController
			c.mu.Lock()
			c.maxRetainedTerminal = 1
			c.mu.Unlock()
			if err := f.root.reclaimDelegateRuntimeCapacity(1); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "lane unlock", isolation: "worktree", want: unproven, state: appwire.SessionWatchStateUnknown, release: func(t *testing.T, f *releasedWatchFixture) {
			f.manageLane(t, "unlock")
		}},
		{name: "lane disposal", isolation: "worktree", want: ended, state: appwire.SessionWatchStateEnded, release: func(t *testing.T, f *releasedWatchFixture) {
			f.manageLane(t, "dispose")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newReleasedWatchFixture(t, tt.isolation, true)

			tt.release(t, f)
			if f.root.delegateController.residentDelegateRuntime(f.delegateID) != nil {
				t.Fatal("release left the runtime resident")
			}
			f.awaitCounts(t, tt.want)
			if state := f.onlyWatchState(t); state != tt.state {
				t.Fatalf("watch state after the release = %q, want %q", state, tt.state)
			}
			if !tt.restores {
				return
			}

			if _, _, err := f.root.restoreColdDelegateAttentionRuntime(f.delegateID); err != nil {
				t.Fatal(err)
			}
			f.awaitCounts(t, ended)
			if state := f.onlyWatchState(t); state != appwire.SessionWatchStateEnded {
				t.Fatalf("watch state after the restore = %q", state)
			}
		})
	}
}

func TestSessionActivityReleaseWithoutWatchesSendsNoWatchesInvalidation(t *testing.T) {
	t.Parallel()
	f := newReleasedWatchFixture(t, "", false)
	if !f.runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("idle release refused")
	}
	if _, _, err := f.root.restoreColdDelegateAttentionRuntime(f.delegateID); err != nil {
		t.Fatal(err)
	}
	f.root.Close()
	<-f.consumed
	if got := len(f.reads); got != 0 {
		t.Fatalf("release and restore of a runtime without watches sent %d watches invalidations", got)
	}
}

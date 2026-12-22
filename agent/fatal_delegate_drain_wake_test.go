package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

type heldFatalDelegate struct {
	parent  *Session
	adapter *fakeErrAdapter
	release func()
}

// holdFatalDelegateBeforeAnnouncement starts a delegate whose first turn fails
// fatally and holds its finalize tail immediately before it announces the
// terminal result to the parent. At that point the child's automatic-drive gate
// is already set, but its terminal result has not reached the parent yet.
func holdFatalDelegateBeforeAnnouncement(t *testing.T, steps []func(llm.Request) (llm.Response, error)) heldFatalDelegate {
	t.Helper()
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal child failure", nil, nil)
	allSteps := append([]func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) { return llm.Response{}, fatalErr },
	}, steps...)
	adapter := newFakeErrAdapter("openai", allSteps)
	client := llm.NewClient()
	client.Register(adapter)

	held, releaseCh := make(chan struct{}), make(chan struct{})
	var heldOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	var childMu sync.Mutex
	var child *subagent

	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			subagentBeforeGenerationAnnounced: func(a *subagent) {
				childMu.Lock()
				child = a
				childMu.Unlock()
				heldOnce.Do(func() {
					close(held)
					<-releaseCh
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(parent.Close)
	t.Cleanup(release)

	result := parent.createDelegate(context.Background(), delegateArgs{Task: "fail once"})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	select {
	case <-held:
	case <-time.After(stallHandshakeTimeout): // TRIPWIRE: real signal from a finalize goroutine; only a genuine hang reaches the stall bound.
		t.Fatal("fatal delegate never reached the pre-announcement hook")
	}
	childMu.Lock()
	gotChild := child
	childMu.Unlock()
	if gotChild == nil {
		t.Fatal("delegate finalization hook did not capture the child")
	}
	if !gotChild.fatalRunGatedSnapshot() {
		t.Fatal("fatal child run did not set its automatic-drive gate")
	}
	return heldFatalDelegate{parent: parent, adapter: adapter, release: release}
}

// A fatal child run sets its automatic-drive gate before its finalize tail
// announces the terminal result to the parent. Until that announcement lands,
// the child is still active drain work: the one-shot drain must not read the
// tree as quiescent and shut the root down before the root can receive the
// child's terminal error.
func TestFatalDelegateFinalizationKeepsDrainWaiting(t *testing.T) {
	held := holdFatalDelegateBeforeAnnouncement(t, nil)

	outstanding, err := held.parent.treeHasOutstandingWork()
	if err != nil {
		t.Fatalf("treeHasOutstandingWork: %v", err)
	}
	if !outstanding {
		t.Fatal("tree read quiescent while a fatal delegate's terminal result was unannounced")
	}
	live, err := held.parent.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent: %v", err)
	}
	if !live {
		t.Fatal("drain read no live component while a fatal delegate's terminal result was unannounced")
	}
	held.parent.acceptTerminalCommunicate()
	terminalLive, err := held.parent.subtreeHasLiveTerminalDrainWork()
	if err != nil {
		t.Fatalf("subtreeHasLiveTerminalDrainWork: %v", err)
	}
	if !terminalLive {
		t.Fatal("terminal drain read dead while a fatal delegate's terminal result was unannounced")
	}
}

// After the fatal delegate's finalize tail announces its terminal result, the
// root's drain must wake and run a notification turn with that result instead
// of returning quiescent while the child's drive gate is set.
func TestFatalDelegateAnnouncementWakesQuietRoot(t *testing.T) {
	held := holdFatalDelegateBeforeAnnouncement(t, []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("root handled fatal child"), nil
		},
	})
	held.parent.acceptTerminalCommunicate()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recheck := make(chan time.Time)
	firstKick := make(chan struct{})
	secondKick := make(chan struct{})
	releaseKick := make(chan struct{})
	var kickCount atomic.Int32
	kick := func(ctx context.Context) error {
		switch kickCount.Add(1) {
		case 1:
			close(firstKick)
		case 2:
			close(secondKick)
			<-releaseKick
		}
		return held.parent.kickDriveTree(ctx)
	}
	type drainResult struct {
		output string
		err    error
	}
	done := make(chan drainResult, 1)
	go func() {
		output, err := held.parent.drainJobTreeWith(ctx, recheck, kick, held.parent.ProcessInputKind)
		done <- drainResult{output: output, err: err}
	}()

	<-firstKick
	select {
	case recheck <- frozenTestTime:
	case got := <-done:
		held.release()
		t.Fatalf("drain returned while a fatal delegate's terminal result was unannounced: output=%q err=%v", got.output, got.err)
	}
	<-secondKick
	held.release()
	close(releaseKick)

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("drain returned error: %v", got.err)
		}
		if got.output != "root handled fatal child" {
			t.Fatalf("drain output = %q, want the root notification-turn response", got.output)
		}
	case <-time.After(stallHandshakeTimeout): // TRIPWIRE: real signal from the deliver/wake path; only a genuine hang reaches the stall bound.
		t.Fatal("quiet root drain did not wake for the fatal delegate terminal result")
	}
	if got := len(held.adapter.Requests()); got != 2 {
		t.Fatalf("provider calls = %d, want child fatal turn plus root notification turn", got)
	}
}

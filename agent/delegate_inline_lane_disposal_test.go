package agent

import (
	"context"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/llm"
)

// Stopping an inline worktree child, or tearing down its cell, disposes the
// lane on the lane cleanup budget. The stop's own deadline bounds the stop
// only. A caller that has gone away, as after an interrupt, does not end the
// disposal. A cleanup budget too short for the disposal leaves the lane in
// place: Stop reports it, and a dispose or the session's close finishes it.

func TestInlineDelegate_StopRemovesTheWorktreeLaneAfterTheCallerIsCancelled(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(started))
	spawned := spawnWorktreeChild(t, r, "outer-cancelled-stop", "cell-cancelled-stop", started)
	lanePath := worktreeChildLane(t, r, spawned)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	stopOut, err := r.s.codeMode.AgentHost().Stop(cancelled, spawned.ID)
	if err != nil {
		t.Fatalf("stop worktree child: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatalf("lane %s was kept after the caller was cancelled; the disposal ran on the caller's context instead of the cleanup budget", lanePath)
	}
	if got, _ := stopOut.(map[string]any)["worktree"]; got != nil {
		t.Fatalf("Stop reported a kept worktree %v; want none", got)
	}
	assertInlineChildReleased(t, r, spawned.ID)
}

func TestInlineDelegate_TeardownCellRemovesWorktreeLanesAfterTheCallerIsCancelled(t *testing.T) {
	t.Parallel()
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(firstStarted, secondStarted))
	const cellID = "cell-cancelled-teardown"
	first := spawnWorktreeChild(t, r, "outer-cancelled-teardown-1", cellID, firstStarted)
	second := spawnWorktreeChild(t, r, "outer-cancelled-teardown-2", cellID, secondStarted)
	lanes := []string{worktreeChildLane(t, r, first), worktreeChildLane(t, r, second)}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	r.s.codeMode.AgentHost().TeardownCell(cancelled, cellID)
	for _, lanePath := range lanes {
		if worktree.CheckoutPresent(lanePath) {
			t.Fatalf("lane %s was kept after the caller was cancelled; its disposal ran on the caller's context instead of the cleanup budget", lanePath)
		}
	}
}

func TestInlineDelegate_StopKeepsTheWorktreeLaneWhenTheCleanupBudgetRunsOut(t *testing.T) {
	started := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(started))
	spawned := spawnWorktreeChild(t, r, "outer-short-budget-stop", "cell-short-budget-stop", started)
	lanePath := worktreeChildLane(t, r, spawned)

	// The cleanup budget has already run out, while the stop's own deadline has
	// plenty of time.
	shortenCloseCascadeBudget(t, 0)

	stopOut, err := r.s.codeMode.AgentHost().Stop(context.Background(), spawned.ID)
	if err != nil {
		t.Fatalf("stop worktree child: %v", err)
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatalf("lane %s was removed with no cleanup budget left; its disposal ran on the stop's own deadline instead of the cleanup budget", lanePath)
	}
	stopMap, ok := stopOut.(map[string]any)
	if !ok {
		t.Fatalf("Stop returned %T (%v), want map[string]any", stopOut, stopOut)
	}
	if got, _ := stopMap["worktree"].(string); filepath.Clean(got) != filepath.Clean(lanePath) {
		t.Fatalf("Stop reported worktree %q, want the lane it kept %q", got, lanePath)
	}
}

func TestInlineDelegate_TeardownCellKeepsWorktreeLanesWhenTheCleanupBudgetRunsOut(t *testing.T) {
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(firstStarted, secondStarted))
	const cellID = "cell-short-budget-teardown"
	first := spawnWorktreeChild(t, r, "outer-short-budget-teardown-1", cellID, firstStarted)
	second := spawnWorktreeChild(t, r, "outer-short-budget-teardown-2", cellID, secondStarted)
	lanes := []string{worktreeChildLane(t, r, first), worktreeChildLane(t, r, second)}

	// The cleanup budget has already run out, while the teardown's own deadline
	// has plenty of time.
	shortenCloseCascadeBudget(t, 0)

	r.s.codeMode.AgentHost().TeardownCell(context.Background(), cellID)
	for _, lanePath := range lanes {
		if !worktree.CheckoutPresent(lanePath) {
			t.Fatalf("lane %s was removed with no cleanup budget left; its disposal ran on the teardown's own deadline instead of the cleanup budget", lanePath)
		}
	}
}

// blockingWorktreeChildren scripts one waiting child per channel: the i-th
// child closes started[i] when it begins and waits until it is stopped.
func blockingWorktreeChildren(started ...chan struct{}) *inlineBlockingAdapter {
	scripts := make([]func(context.Context, llm.Request) (llm.Response, error), len(started))
	for i, begun := range started {
		scripts[i] = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
			close(begun)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		}
	}
	return &inlineBlockingAdapter{childScripts: scripts}
}

func newInlineWorktreeRepo(t *testing.T, adapter *inlineBlockingAdapter) *wtRepo {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	r := newWorktreeRepoWithConfig(t, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
	}, withClient(client), withProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))))
	adapter.setRootID(r.s.ID())
	return r
}

// spawnWorktreeChild starts an inline child in its own worktree and returns
// once the child is running.
func spawnWorktreeChild(t *testing.T, r *wtRepo, outerCallID, cellID string, started <-chan struct{}) codemode.BridgeAgentSpawnResult {
	t.Helper()
	spawned, err := r.s.codeMode.AgentHost().Spawn(context.Background(), context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{
		Prompt:    "worktree child",
		Isolation: "worktree",
	})
	if err != nil {
		t.Fatalf("spawn worktree child: %v", err)
	}
	<-started
	return spawned
}

func worktreeChildLane(t *testing.T, r *wtRepo, spawned codemode.BridgeAgentSpawnResult) string {
	t.Helper()
	lanePath := delegateAggregateSnapshot(t, r.s.delegateController, spawned.ID).Descriptor.WorkingDir
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatalf("worktree lane %s is not present after spawn", lanePath)
	}
	return lanePath
}

// assertInlineChildReleased fails when a stopped child still holds a resident
// session.
func assertInlineChildReleased(t *testing.T, r *wtRepo, id string) {
	t.Helper()
	r.s.delegateController.mu.Lock()
	live := r.s.delegateController.live[id]
	r.s.delegateController.mu.Unlock()
	if live != nil && live.runtime != nil {
		t.Fatalf("stopped child %s still holds its resident session", id)
	}
}

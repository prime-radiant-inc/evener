package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func waitForIdleReleaseRunner(t *testing.T, sub *subagent, label string) {
	t.Helper()
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(idleReleaseFirstGenerationTripwire):
		t.Fatalf("%s did not finish", label)
	}
}

// TestDelegateIdleRelease_ReleasesWholeSubtreeLeafFirst pins the depth-2
// contract of the idle release: a terminal delegate whose own child delegate
// is also terminal must release BOTH resident runtimes. The release enumerates
// the subtree itself because the parent's retirement teardown deliberately
// never drains its own children (session_lifecycle's !retirement guards), so a
// release touching only the delegate's own session would strand the
// grandchild's process-local resources — stdio MCP servers included — for the
// life of the daemon. That was the reviews' worst finding against a naive
// option B, and both assertions here fail against it: the claim entries would
// be the delegate alone, and the grandchild's teardown pass would still be
// unspent.
//
// Teardown itself is asserted through the single-pass contract: a runtime
// already released under releaseRetirement answers a second
// releaseRuntime(releaseRetirement) with errRetirementTeardownSpent.
//
// The finalize tail's scheduling hook is disabled through the testOnly seam so
// this test drives releaseIdleRuntimeAfterFinalize directly and observes the
// two-member claim deterministically instead of racing a grace timer; the
// scheduled path end to end is TestIntg_DelegateIdleReleasesStdioMCPServer.
func TestDelegateIdleRelease_ReleasesWholeSubtreeLeafFirst(t *testing.T) {
	workspace := t.TempDir()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "call_spawn_child",
			Name:      "delegate",
			Arguments: json.RawMessage(`{"prompt":"grandchild sentinel task"}`),
			Type:      "function",
		})
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("grandchild done") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("parent done") })
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:            true,
			minimalSystemPrompt:        true,
			sandboxProber:              bwrapCapableProber(workspace),
			disableDelegateIdleRelease: true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	one := 1
	parentRes := sess.createDelegate(context.Background(), delegateArgs{
		Task:                "spawn one child delegate, then finish",
		DelegationAllowance: &one,
	})
	if parentRes.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", parentRes.Err, parentRes.Status, parentRes.Reason)
	}
	sub := sess.subagents.get(parentRes.ChildSessionID)
	if sub == nil {
		t.Fatalf("parent delegate missing from root manager: %+v", parentRes)
	}
	waitForIdleReleaseRunner(t, sub, "parent delegate runner")

	tree := sess.delegateController
	tree.mu.Lock()
	var grandchildID, grandchildChildID string
	children := 0
	for id, agg := range tree.durable {
		if agg.Descriptor.ParentDelegateID == parentRes.DelegateID {
			children++
			grandchildID, grandchildChildID = id, agg.Descriptor.ChildSessionID
		}
	}
	parentLive := tree.live[parentRes.DelegateID]
	grandchildLive := tree.live[grandchildID]
	tree.mu.Unlock()
	if children != 1 {
		t.Fatalf("parent delegate has %d child delegates, want exactly 1 (fixture script derailed)", children)
	}
	if parentLive == nil || parentLive.runtime == nil || grandchildLive == nil || grandchildLive.runtime == nil {
		t.Fatal("expected both subtree runtimes resident before the release")
	}
	parentSess, grandchildSess := parentLive.runtime, grandchildLive.runtime
	grandchildSub := parentSess.subagents.get(grandchildChildID)
	if grandchildSub == nil {
		t.Fatal("grandchild record missing from the parent runtime's manager before the release")
	}
	// The grandchild runs on its own runner; its result reaches the parent
	// before that runner reports done, which claimSettledIdleSubtree relies on.
	waitForIdleReleaseRunner(t, grandchildSub, "grandchild delegate runner")

	claim := claimSettledIdleSubtree(t, tree, parentRes.DelegateID, parentSess, grandchildSess)
	if got, want := reclamationDelegateIDs(claim), []string{grandchildID, parentRes.DelegateID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claim entries = %v, want leaf-first %v", got, want)
	}
	if err := tree.AbortRuntimeReclamation(claim); err != nil {
		t.Fatalf("AbortRuntimeReclamation: %v", err)
	}

	// The production entrypoint: the parent runtime's own finalize-tail call.
	if !parentSess.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("releaseIdleRuntimeAfterFinalize refused the terminal two-member subtree")
	}

	if got := sess.subagents.get(parentRes.ChildSessionID); got != nil {
		t.Fatal("released parent's record still hooked into the root manager")
	}
	if got := parentSess.subagents.get(grandchildChildID); got != nil {
		t.Fatal("released grandchild's record still hooked into the parent runtime's manager")
	}
	tree.mu.Lock()
	parentLive = tree.live[parentRes.DelegateID]
	grandchildLive = tree.live[grandchildID]
	aggregates := []*delegatestore.Aggregate{tree.durable[parentRes.DelegateID], tree.durable[grandchildID]}
	tree.mu.Unlock()
	if parentLive == nil || parentLive.runtime != nil || grandchildLive == nil || grandchildLive.runtime != nil {
		t.Fatalf("live runtime pointers after release: parent=%+v grandchild=%+v", parentLive, grandchildLive)
	}
	for _, agg := range aggregates {
		if agg == nil || agg.Phase != delegatestore.PhaseIdle || agg.LatestOutcome == nil {
			t.Fatalf("released delegate lost durable identity for cold restore: %+v", agg)
		}
	}
	// Both teardown passes spent: the release tore down each member itself,
	// leaf-first — which the parent's retirement teardown alone never would.
	if err := parentSess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("parent runtime teardown pass after release: err = %v, want errRetirementTeardownSpent", err)
	}
	if err := grandchildSess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("grandchild runtime teardown pass after release: err = %v, want errRetirementTeardownSpent (a depth-2 release must tear the descendant down itself)", err)
	}
}

// wideSubtreeReleaseProbe records what the idle release's member-teardown
// probes observed over one driven wide-subtree release: which members'
// teardowns started and settled, in what order, and how many same-depth
// children were mid-teardown at once.
type wideSubtreeReleaseProbe struct {
	parentSess    *Session
	childRuntimes map[string]*Session
	childIDs      []string
	// parentSeq is the claim root's member-teardown start sequence number.
	parentSeq   uint64
	parentStart bool
	maxInFlight int
	settledAt   map[string]uint64 // keyed by runtime session id
}

// driveWideSubtreeIdleRelease builds a depth-2 delegate tree — one parent
// delegate whose single scripted turn spawns wideChildren leaf delegates —
// waits for every member to finalize, claims the subtree, and drives the
// parent runtime's own finalize-tail release. The member-teardown probes
// hold each CHILD's teardown until all wideChildren are in flight or
// parkDeadline passes, so the concurrency the release chose is observable
// rather than racy: a wave that launches the whole depth at once reaches
// the rendezvous, while a serial or capped one burns the deadline batch
// by batch. Everything the callers assert on is captured after the
// release fully drained, so the returned state is quiescent.
func driveWideSubtreeIdleRelease(t *testing.T, wideChildren, limit int, parkDeadline time.Duration) *wideSubtreeReleaseProbe {
	t.Helper()

	workspace := t.TempDir()
	// The adapter scripts the parent's turn as ONE response carrying
	// every delegate spawn. The spawns all fire inside the parent's first
	// turn, so the tree's SHAPE is fixed before any follow-up call
	// happens. Every later turn is answered by agenttest.ExecutionAdapter's
	// exhausted-script fallback, a terminal communicate: the parent's
	// post-tool call and each child's first call end their member's turn
	// in whatever global order they race, and a wake that presents a
	// report ends it with a result tool call rather than bare text.
	// Spawning from a finished parent is not an option (its lease is
	// spent), and spawning one-at-a-time across turns lets the parent eat
	// a child's finish — the one-response spawn wave avoids both.
	adapter := &agenttest.ExecutionAdapter{}
	adapter.Script(func(context.Context) (llm.Response, error) {
		calls := make([]llm.ToolCallData, wideChildren)
		for i := range calls {
			calls[i] = llm.ToolCallData{
				ID:        fmt.Sprintf("call_spawn_child_%d", i),
				Name:      "delegate",
				Arguments: json.RawMessage(`{"prompt":"wide child sentinel task","delegation_allowance":0}`),
				Type:      "function",
			}
		}
		return agenttest.ToolCallResponse(calls...), nil
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))

	// The probe's rendezvous state, shared with the teardown goroutines the
	// release spawns. Everything it touches is mutex- or atomic-guarded.
	var probeMu sync.Mutex
	var probeSeq atomic.Uint64
	var childInFlight, childMaxInFlight int
	childSessions := make(map[string]bool)
	startedAt := make(map[string]uint64)
	settledAt := make(map[string]uint64)
	memberStarted := func(s *Session) {
		probeMu.Lock()
		seq := probeSeq.Add(1)
		startedAt[s.id] = seq
		isChild := childSessions[s.id]
		if isChild {
			childInFlight++
			if childInFlight > childMaxInFlight {
				childMaxInFlight = childInFlight
			}
		}
		probeMu.Unlock()
		if !isChild {
			return
		}
		deadline := time.Now().Add(parkDeadline)
		for {
			probeMu.Lock()
			inFlight := childInFlight
			probeMu.Unlock()
			if inFlight == wideChildren || time.Now().After(deadline) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	memberSettled := func(s *Session) {
		probeMu.Lock()
		defer probeMu.Unlock()
		settledAt[s.id] = probeSeq.Add(1)
		if childSessions[s.id] {
			childInFlight--
		}
	}

	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 5,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:            true,
			minimalSystemPrompt:        true,
			sandboxProber:              bwrapCapableProber(workspace),
			disableDelegateIdleRelease: true,
			idleTeardownConcurrency:    &limit,
			idleTeardownMemberStarted:  memberStarted,
			idleTeardownMemberSettled:  memberSettled,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	allowance := wideChildren
	parentRes := sess.createDelegate(context.Background(), delegateArgs{
		Task:                "spawn leaf children, then finish",
		DelegationAllowance: &allowance,
	})
	if parentRes.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", parentRes.Err, parentRes.Status, parentRes.Reason)
	}
	sub := sess.subagents.get(parentRes.ChildSessionID)
	if sub == nil {
		t.Fatalf("parent delegate missing from root manager: %+v", parentRes)
	}
	waitForIdleReleaseRunner(t, sub, "parent delegate runner")

	// The parent's single scripted turn spawned the whole wave, so the
	// tree's shape is already fixed; the children finish on their own
	// runners. Wait for each through the parent runtime's manager.
	tree := sess.delegateController
	tree.mu.Lock()
	parentLive := tree.live[parentRes.DelegateID]
	var childIDs []string
	childSessionIDs := make([]string, 0, wideChildren)
	for id, agg := range tree.durable {
		if agg.Descriptor.ParentDelegateID == parentRes.DelegateID {
			childIDs = append(childIDs, id)
			childSessionIDs = append(childSessionIDs, agg.Descriptor.ChildSessionID)
			childSessions[agg.Descriptor.ChildSessionID] = true
		}
	}
	tree.mu.Unlock()
	if parentLive == nil || parentLive.runtime == nil {
		t.Fatal("expected the parent runtime resident before the children settle")
	}
	parentSess := parentLive.runtime
	if len(childIDs) != wideChildren {
		t.Fatalf("parent delegate has %d child delegates, want %d (fixture script derailed)", len(childIDs), wideChildren)
	}
	for i, csid := range childSessionIDs {
		childSub := parentSess.subagents.get(csid)
		if childSub == nil {
			t.Fatalf("child %s missing from the parent runtime's manager", csid)
		}
		waitForIdleReleaseRunner(t, childSub, fmt.Sprintf("child delegate runner %d", i))
	}

	childRuntimes := make(map[string]*Session, wideChildren)
	tree.mu.Lock()
	for _, id := range childIDs {
		if live := tree.live[id]; live != nil {
			childRuntimes[id] = live.runtime
		}
	}
	tree.mu.Unlock()
	slices.Sort(childIDs)
	for _, id := range childIDs {
		if childRuntimes[id] == nil {
			t.Fatalf("expected child %s runtime resident before the release", id)
		}
	}

	members := []*Session{parentSess}
	for _, id := range childIDs {
		members = append(members, childRuntimes[id])
	}
	claim := claimSettledIdleSubtree(t, tree, parentRes.DelegateID, members...)
	want := append([]string(nil), childIDs...)
	want = append(want, parentRes.DelegateID)
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, want) {
		t.Fatalf("claim entries = %v, want leaf-first %v", got, want)
	}
	if err := tree.AbortRuntimeReclamation(claim); err != nil {
		t.Fatalf("AbortRuntimeReclamation: %v", err)
	}

	// The production entrypoint: the parent runtime's own finalize-tail call.
	if !parentSess.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("releaseIdleRuntimeAfterFinalize refused the terminal wide subtree")
	}

	// The release drained before returning (every batch joined), so the
	// probe state is quiescent.
	probeMu.Lock()
	defer probeMu.Unlock()
	parentSeq, parentStart := startedAt[parentRes.ChildSessionID]
	return &wideSubtreeReleaseProbe{
		parentSess:    parentSess,
		childRuntimes: childRuntimes,
		childIDs:      childIDs,
		parentSeq:     parentSeq,
		parentStart:   parentStart,
		maxInFlight:   childMaxInFlight,
		settledAt:     settledAt,
	}
}

// assertWideSubtreeReleaseSettled pins the shared post-release contracts:
// the claim root's teardown ran, every child's teardown settled before the
// root started (leaf-first held across the wave or batch boundary), and
// every member's retirement teardown pass is spent — the release tore each
// member down itself.
func assertWideSubtreeReleaseSettled(t *testing.T, probe *wideSubtreeReleaseProbe) {
	t.Helper()
	if !probe.parentStart {
		t.Fatal("the claim root's member teardown never started")
	}
	for _, id := range probe.childIDs {
		childSettled, settled := probe.settledAt[probe.childRuntimes[id].id]
		if !settled {
			t.Fatalf("child %s teardown never settled", id)
		}
		if childSettled >= probe.parentSeq {
			t.Fatalf("claim root started its teardown at seq %d before descendant %s settled at seq %d: leaf-first violated", probe.parentSeq, id, childSettled)
		}
	}

	// Every teardown body ran to completion: each member's pass is spent.
	if err := probe.parentSess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("parent runtime teardown pass after release: err = %v, want errRetirementTeardownSpent", err)
	}
	for _, id := range probe.childIDs {
		if err := probe.childRuntimes[id].releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
			t.Fatalf("child %s teardown pass after release: err = %v, want errRetirementTeardownSpent", id, err)
		}
	}
}

// TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently pins the
// bounded-parallel contract of the idle release's member teardown. A member
// teardown is wait-dominated — the runtime close signals processes and honors
// bounded waits, and a stdio MCP member's close can take seconds — so a
// serial release makes a wide subtree's wall clock the member count times one
// member's close. The four same-depth children here must settle CONCURRENTLY
// (the probe holds each child's teardown until all four are in flight, so the
// assertion is a rendezvous, not a scheduling race), while the claim root
// itself never starts before every descendant settled: the leaf-first
// ordering the depth-2 contract test pins, held across the wave boundary.
func TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently(t *testing.T) {
	const (
		wideChildren = 4
		limit        = wideChildren
	)
	probe := driveWideSubtreeIdleRelease(t, wideChildren, limit, 3*time.Second)
	if probe.maxInFlight != wideChildren {
		t.Fatalf("idle release settled the same-depth members serially: max concurrent child teardowns = %d, want %d", probe.maxInFlight, wideChildren)
	}
	assertWideSubtreeReleaseSettled(t, probe)
}

// TestDelegateIdleRelease_CapsConcurrentMemberTeardown pins the bound
// itself: no more than idleTeardownConcurrency same-depth members may be
// mid-teardown at once. The concurrency test above runs one batch (four
// members, limit four), which cannot tell a bounded wave from an unbounded
// one; three same-depth children under a limit of two here force the
// multi-batch path, and the probe's rendezvous makes the cap observable in
// both directions — an unbounded wave launches all three before any settles
// (max in flight 3), while the capped one parks each batch at the rendezvous
// and never holds more than two. Leaf-first still holds across the batches:
// the claim root waits for the last batch to drain.
func TestDelegateIdleRelease_CapsConcurrentMemberTeardown(t *testing.T) {
	const (
		wideChildren = 3
		limit        = 2
	)
	probe := driveWideSubtreeIdleRelease(t, wideChildren, limit, 500*time.Millisecond)
	if probe.maxInFlight > limit {
		t.Fatalf("idle release tore down %d same-depth members at once, want at most %d", probe.maxInFlight, limit)
	}
	assertWideSubtreeReleaseSettled(t, probe)
}

// TestDelegateIdleRelease_RefusesSharedTaskStoreOwner: releasing a subtree
// that owns a shared task store would strand the resolver's next cold
// restore on the owner-residency check, so the claim must refuse —
// terminally, with no retry.
func TestDelegateIdleRelease_RefusesSharedTaskStoreOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	seedDelegateReclaimRuntime(t, c, "dlg_owner", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_resolver", "", time.Unix(5, 0).UTC(), false, false)
	c.mu.Lock()
	c.durable["dlg_resolver"].Descriptor.SharedTaskStoreOwnerSessionID = c.durable["dlg_owner"].Descriptor.ChildSessionID
	c.mu.Unlock()
	claim, retryable, err := c.ClaimIdleRuntimeRelease("dlg_owner")
	if err != nil {
		t.Fatalf("ClaimIdleRuntimeRelease: %v", err)
	}
	if claim != nil {
		t.Fatal("claim admitted a subtree owning a shared task store")
	}
	if retryable {
		t.Fatal("shared-task-store refusal must be terminal, not retried")
	}
}

// TestDelegateIdleRelease_RefusesWhileManagerChildRuns: a manager child the
// durable subtree never tracked must not be abandoned mid-run by an
// opportunistic release of its owner — the pre-gate refuses while it runs,
// and once it finishes, the release settles the child with the member
// instead of leaving the record to outlive the runtime that held it.
func TestDelegateIdleRelease_RefusesWhileManagerChildRuns(t *testing.T) {
	t.Parallel()
	_, tree, result, runtime := newResidentRetirementIdleDelegate(t)

	// The manager-only child: a record no durable delegate backs, still
	// running. No production spawn creates these today — every manager
	// insertion is the stable-delegate machinery — so this pins the
	// invariant a stray one cannot violate.
	legacyDone := make(chan struct{})
	legacy := &subagent{id: "legacy-child-sentinel", sess: newSession(t), done: legacyDone}
	runtime.subagents.mu.Lock()
	runtime.subagents.children.Track(legacy.id, legacy)
	runtime.subagents.mu.Unlock()

	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded while a manager child was still running")
	}
	tree.mu.Lock()
	stillResident := tree.live[result.DelegateID].runtime
	tree.mu.Unlock()
	if stillResident != runtime {
		t.Fatal("refused release changed residency")
	}

	close(legacyDone)
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release refused after the manager child finished")
	}
	if err := legacy.sess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("manager child was not settled with the release: err = %v, want errRetirementTeardownSpent", err)
	}
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("owner runtime teardown pass after release: err = %v, want errRetirementTeardownSpent", err)
	}
}

func queueIdleReleaseJob(runtime *Session) func() {
	runtime.pendingJobNotifsMu.Lock()
	runtime.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-residue-sentinel",
		Status: "completed",
	})
	runtime.pendingJobNotifsMu.Unlock()
	return func() {
		runtime.pendingJobNotifsMu.Lock()
		runtime.jobNotifs.Drain()
		runtime.pendingJobNotifsMu.Unlock()
	}
}

// newResidentRetirementIdleDelegate builds the live retirement fixture with one
// terminal-idle delegate whose runtime is still resident, returning that
// runtime for the production release entrypoint under test.
func newResidentRetirementIdleDelegate(t *testing.T) (*Session, *delegateTreeController, delegateResult, *Session) {
	t.Helper()
	root, tree, _ := newRetirementDelegateController(t)
	t.Cleanup(func() { root.Close() })
	result := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	live := tree.live[result.DelegateID]
	tree.mu.Unlock()
	if live == nil || live.runtime == nil {
		t.Fatal("fixture delegate is not resident before the release")
	}
	return root, tree, result, live.runtime
}

// TestDelegateIdleRelease_PregateRefusalLeavesRuntimeWarm: the pre-gates
// exist so a mid-release refusal can never strand an already-spent teardown
// pass, so a refusal must leave everything untouched — the runtime resident,
// the record hooked, no claim held — and the same entrypoint must succeed
// once the residue settles. The fixture disables the scheduled release, so
// the refusal here cannot re-arm a retry timer behind the test's back.
func TestDelegateIdleRelease_PregateRefusalLeavesRuntimeWarm(t *testing.T) {
	t.Parallel()
	root, tree, result, runtime := newResidentRetirementIdleDelegate(t)

	// Plant exactly the residue the first pre-gate refuses on: a queued job
	// notification no turn has accepted yet.
	drain := queueIdleReleaseJob(runtime)

	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with queued residue; the pre-gate must refuse")
	}
	tree.mu.Lock()
	stillResident := tree.live[result.DelegateID].runtime
	held := len(tree.reclaiming)
	tree.mu.Unlock()
	if stillResident != runtime {
		t.Fatalf("refused release changed residency: got %p, want the exact warm runtime %p", stillResident, runtime)
	}
	if held != 0 {
		t.Fatalf("refused release left %d claim(s) held", held)
	}
	if got := root.subagents.get(result.ChildSessionID); got == nil || got.sess != runtime {
		t.Fatal("refused release unhooked the delegate record")
	}

	// Once the residue settles, the same entrypoint releases the runtime.
	drain()
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release refused after residue settled")
	}
	tree.mu.Lock()
	released := tree.live[result.DelegateID].runtime
	tree.mu.Unlock()
	if released != nil {
		t.Fatal("release after residue settled left the runtime resident")
	}
}

func newIdleReleaseSession(t *testing.T, afterRestore func(string, *subagent)) (*Session, *agenttest.FakeClock) {
	t.Helper()
	workspace := t.TempDir()
	adapter := &fakeAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	fake := agenttest.NewFakeClock()
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		ForceRealIO:      true,
		clock:            fake,
		testOnly: testConfig{
			skipGitSnapshot:               true,
			minimalSystemPrompt:           true,
			sandboxProber:                 bwrapCapableProber(workspace),
			afterDelegateAttentionRestore: afterRestore,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, fake
}

func runIdleReleaseDelegate(t *testing.T, sess *Session) (delegateResult, *subagent) {
	t.Helper()
	res := sess.createDelegate(context.Background(), delegateArgs{Task: "idle sentinel"})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	sub := sess.subagents.get(res.ChildSessionID)
	if sub == nil {
		t.Fatalf("delegate missing from manager: %+v", res)
	}
	waitForIdleReleaseRunner(t, sub, "delegate runner")
	return res, sub
}

// TestDelegateIdleRelease_RetriesAfterPregateRefusal: a grace timer that
// fires into residue must not lose the release to a one-shot refusal — the
// refusal re-arms one more grace window, and the retry, not any caller,
// releases the runtime once the residue settles. The session clock is the
// package's fake, so the grace timers fire only when the test advances
// virtual time: the residue plant can never race the first timer.
func TestDelegateIdleRelease_RetriesAfterPregateRefusal(t *testing.T) {
	t.Parallel()
	sess, fake := newIdleReleaseSession(t, nil)
	res, sub := runIdleReleaseDelegate(t, sess)
	tree := sess.delegateController

	// Plant the residue, then force the refusal through the same entrypoint
	// the timer fires into: the refusal itself re-arms the retry. Virtual
	// time has not moved, so no grace timer can fire behind the plant.
	runtime := sub.sess
	drain := queueIdleReleaseJob(runtime)
	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with queued residue; the pre-gate must refuse")
	}
	tree.mu.Lock()
	stillResident := tree.live[res.DelegateID].runtime
	tree.mu.Unlock()
	if stillResident == nil {
		t.Fatal("refused release released the runtime anyway")
	}

	// The residue settles; the re-armed retry — not this test — must do the
	// release. The re-arm replaced the original timer, so one advance past
	// the grace fires the single outstanding retry, which releases the
	// runtime.
	drain()
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	testwait.Until(t, "re-armed retry to release the runtime after residue settled", func() bool {
		tree.mu.Lock()
		released := tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
		tree.mu.Unlock()
		return released
	})
}

func TestDelegateIdleRelease_RetriesPreserveRetirementDeadline(t *testing.T) {
	t.Parallel()
	root, fake := newIdleReleaseSession(t, nil)
	res := retirementIdleDelegate(t, root)
	tree := root.delegateController
	tree.mu.Lock()
	tree.holdAttentionRestoreLocked(res.DelegateID)
	child := tree.live[res.DelegateID].runtime
	token := tree.nextToken
	arm := tree.idleReleaseTimers[res.DelegateID].arm
	tree.mu.Unlock()

	// Drive grace callbacks before the coincident retirement tick.
	clk := newRetirementAckClock()
	clk.FakeClock = fake
	ctrl, err := NewRetirementController(time.Minute, clk)
	if err != nil {
		t.Fatal(err)
	}
	startRetirementRun(t, ctrl, commitClaim(ctrl))
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	clk.awaitArm(t)
	deadline := fake.Now().Add(time.Minute)
	advanceGrace := func(wantClaim bool) {
		t.Helper()
		fake.Advance(delegateIdleReleaseDelayDefault)
		fake.Drain()
		tree.mu.Lock()
		next := tree.idleReleaseTimers[res.DelegateID].arm
		claimed := tree.nextToken != token
		tree.mu.Unlock()
		if claimed != wantClaim {
			t.Fatalf("grace callback at %v claimed subtree: %v", fake.Now(), claimed)
		}
		if next <= arm {
			t.Fatalf("grace timer did not rearm: %d -> %d", arm, next)
		}
		arm = next
		if got := ctrl.Snapshot().Deadline; !got.Equal(deadline) {
			t.Errorf("after grace callback at %v, deadline = %v, want %v", fake.Now(), got, deadline)
		}
	}
	advanceGrace(false) // Attention restore refuses before claiming.
	tree.releaseAttentionRestoreHold(res.DelegateID)
	// A detached watch's terminal flush reserves the local runtime even
	// when it has no pending sends. Leave it in place through TryClaim.
	jm := child.jobManager
	jm.mu.Lock()
	jm.rememberDetachedPendingLocked(&watchConfig{})
	jm.mu.Unlock()
	advanceGrace(true) // The local pre-gate aborts the provisional claim.
	claim, snapshot, err := ctrl.TryClaim(false)
	if err != nil || claim == nil {
		t.Fatalf("automatic claim at original deadline: %+v, %v", snapshot, err)
	}
	if err := ctrl.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
}

// TestDelegateIdleRelease_RefusalsKeepSingleGraceTimer: every transient
// refusal re-arms the grace window through the same funnel the finalize tail
// armed, and the re-arm must REPLACE the outstanding timer, never stack a
// second one — at most one grace timer per delegate is ever armed, however
// many refusals intervene. The single surviving timer still owns the
// release: once the residue settles, one advance releases the runtime
// exactly once, and the success re-arms nothing.
func TestDelegateIdleRelease_RefusalsKeepSingleGraceTimer(t *testing.T) {
	t.Parallel()
	sess, fake := newIdleReleaseSession(t, nil)

	// Grace windows are one-shot AfterFunc callbacks. The delegate also parks a
	// quiet-watchdog ticker on this clock, and that ticker's Stop runs on a
	// context.AfterFunc goroutine nothing here can await, so a count of every
	// waiter is racy; PendingCallbacks counts only the grace windows.
	callbacksBefore := fake.PendingCallbacks()
	res, sub := runIdleReleaseDelegate(t, sess)
	tree := sess.delegateController
	runtime := sub.sess
	// The finalize tail arms the grace timer after the done handshake, and
	// installs it as the delegate's one timer in a second step. The clock
	// already counts the timer in between, where a refusal's own timer would
	// stand beside it until the tail stopped the older one.
	testwait.Until(t, "finalize tail to install the grace timer", func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.idleReleaseTimers[res.DelegateID].timer != nil
	})
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("the finalize tail left %d grace timers armed, want 1", got)
	}

	// Plant the residue and refuse twice through the entrypoint the timer
	// fires into: each refusal re-arms through the same funnel, so the two
	// retries must collapse onto the one outstanding grace timer.
	drain := queueIdleReleaseJob(runtime)
	for range 2 {
		if runtime.releaseIdleRuntimeAfterFinalize() {
			t.Fatal("release succeeded with queued residue; the pre-gate must refuse")
		}
	}
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("two transient refusals left %d grace timers armed, want the single re-armed one", got)
	}

	// The residue settles; the one surviving timer — not any caller — must
	// release the runtime exactly once, and the success re-arms nothing.
	drain()
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	testwait.Until(t, "surviving grace timer to release the runtime after residue settled", func() bool {
		tree.mu.Lock()
		released := tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
		tree.mu.Unlock()
		return released
	})
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 0 {
		t.Fatalf("successful release left %d grace timers armed, want none", got)
	}
}

// TestDelegateIdleRelease_PregateRefusesLocalRetirementResidue: the idle
// release pre-gate must refuse on the same session-local residue retirement
// refuses on — a delegate-delivery parcel the pump has not consumed and a
// manager that has begun closing — because a teardown through either would
// abandon work mid-flight. Each refusal re-arms the retry, so the settled
// runtime still releases through the timer, never through a forced teardown.
func TestDelegateIdleRelease_PregateRefusesLocalRetirementResidue(t *testing.T) {
	t.Parallel()
	sess, fake := newIdleReleaseSession(t, nil)
	res, sub := runIdleReleaseDelegate(t, sess)
	tree := sess.delegateController
	runtime := sub.sess

	stillResident := func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.live[res.DelegateID] != nil && tree.live[res.DelegateID].runtime != nil
	}

	// Residue 1: a queued delegate-delivery parcel the pump has not consumed.
	// Virtual time has not moved, so the finalize-armed grace timer cannot
	// fire behind the plant.
	runtime.delegateDeliveryMu.Lock()
	runtime.pendingDelegateDeliveries = append(runtime.pendingDelegateDeliveries, delegateDeliveryPlan{})
	runtime.delegateDeliveryMu.Unlock()
	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with a queued delegate delivery; the pre-gate must refuse")
	}
	if !stillResident() {
		t.Fatal("refused release released the runtime anyway")
	}
	runtime.delegateDeliveryMu.Lock()
	runtime.pendingDelegateDeliveries = nil
	runtime.delegateDeliveryMu.Unlock()

	// Residue 2: the manager has begun closing.
	runtime.subagents.mu.Lock()
	open := runtime.subagents.children
	runtime.subagents.children = children.Registry[*subagent]{}
	runtime.subagents.children.DrainForClose()
	runtime.subagents.mu.Unlock()
	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with the manager closing; the pre-gate must refuse")
	}
	if !stillResident() {
		t.Fatal("refused release released the runtime anyway")
	}
	runtime.subagents.mu.Lock()
	runtime.subagents.children = open
	runtime.subagents.mu.Unlock()

	// Every refusal re-armed a retry; one advance past the grace fires the
	// single outstanding retry the re-arms converged on, and it releases the
	// now-quiescent runtime.
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	testwait.Until(t, "re-armed retry to release the runtime after local retirement residue settled", func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
	})
}

// TestDelegateAttentionRestore_HoldsOffIdleReleaseMidWake pins the one window
// a grace timer can reap a runtime the attention wake is about to use: a cold
// restoration installs the runtime with no generation advance, so until the
// reservation commits the runtime reads as plain terminal-idle to the release
// claims. The wake pass must hold the delegate off ClaimIdleRuntimeRelease for
// the whole restore-to-decision span — a claim landing first commits the
// reservation against a husk and the wake retry pays a second cold restore —
// and must release the hold at pass exit, declined or not, so a declined wake
// leaves the restored runtime reapable instead of pinned warm forever.
func TestDelegateAttentionRestore_HoldsOffIdleReleaseMidWake(t *testing.T) {
	t.Parallel()
	var wakeHook func(delegateID string, restored *subagent)
	sess, _ := newIdleReleaseSession(t, func(delegateID string, restored *subagent) {
		if wakeHook != nil {
			wakeHook(delegateID, restored)
		}
	})
	res, sub := runIdleReleaseDelegate(t, sess)
	runtime := sub.sess
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("fixture: idle release refused; setup broken")
	}
	tree := sess.delegateController
	if _, err := tree.openDelegateAttention(res.DelegateID, "delegate:mid-wake-sentinel"); err != nil {
		t.Fatalf("open delegate attention: %v", err)
	}

	hookFired := false
	var restoredSub *subagent
	wakeHook = func(delegateID string, restored *subagent) {
		hookFired = true
		restoredSub = restored
		if delegateID != res.DelegateID {
			t.Errorf("wake pass restored %q, want %q", delegateID, res.DelegateID)
		}
		// The mid-wake claim must refuse: the wake pass owns this runtime
		// until it reserves or declines.
		claim, _, err := tree.ClaimIdleRuntimeRelease(res.DelegateID)
		if err != nil {
			t.Fatalf("claim during attention wake: %v", err)
		}
		if claim != nil {
			_ = tree.AbortRuntimeReclamation(claim)
			t.Fatalf("idle release claimed a runtime mid attention wake; the pass must hold the delegate until the wake decides")
		}
		// Decline the drive so the pass exits without a reservation; the
		// pending attention stays durable for the wake retry to re-drive.
		restored.mu.Lock()
		restored.running = true
		restored.mu.Unlock()
		// A second, overlapping wake pass selects the same delegate: holds
		// must count, so this pass's exit cannot drop the other pass's hold.
		tree.mu.Lock()
		tree.holdAttentionRestoreLocked(res.DelegateID)
		tree.mu.Unlock()
	}
	sess.drivePendingDelegateAttention()
	if !hookFired {
		t.Fatal("wake pass restored nothing; fixture setup broken")
	}
	if restoredSub == nil {
		t.Fatal("wake pass reported no restored subagent")
	}
	restoredSub.mu.Lock()
	restoredSub.running = false
	restoredSub.mu.Unlock()

	// This pass exited, but the overlapping pass still holds the delegate:
	// the claim must keep refusing.
	claim, _, err := tree.ClaimIdleRuntimeRelease(res.DelegateID)
	if err != nil {
		t.Fatalf("claim while an overlapping wake pass still holds: %v", err)
	}
	if claim != nil {
		_ = tree.AbortRuntimeReclamation(claim)
		t.Fatal("a pass exit dropped an overlapping pass's hold; holds must count")
	}
	// The overlapping pass finishes: its release reopens the claim window,
	// so the restored runtime is plain terminal-idle again and the claim
	// succeeds; the abort hands residency straight back.
	tree.releaseAttentionRestoreHold(res.DelegateID)
	claim, _, err = tree.ClaimIdleRuntimeRelease(res.DelegateID)
	if err != nil {
		t.Fatalf("claim after the last overlapping pass exited: %v", err)
	}
	if claim == nil {
		t.Fatal("released holds left the delegate unclaimable; the last pass's exit must reopen the claim window")
	}
	_ = tree.AbortRuntimeReclamation(claim)
}

// TestDelegateAttentionRestoreHold_RefusesSubtreeBeforeLiveEntry: a held
// delegate with no live entry yet — a cold restore mid-install, before the
// runtime publishes — must still refuse reclamation of any subtree
// containing it, so the restored parent a chain restore is still using
// cannot be swept by a grace timer while the child install is in flight.
func TestDelegateAttentionRestoreHold_RefusesSubtreeBeforeLiveEntry(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	// The child's generation must run under a live parent, so interleave:
	// start the parent, finish the child, then finish the parent.
	parent := startHarnessDelegateGeneration(t, c, rootDelegateActor("root-session"), "dlg_parent", &Session{})
	finishHarnessDelegateGeneration(t, c, delegateActor{lease: &parent}, "dlg_child")
	if _, err := c.FinishGeneration(parent, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "fixture"}); err != nil {
		t.Fatalf("finish parent generation: %v", err)
	}
	// The parent is now genuinely resident terminal-idle: one finished
	// generation, a published runtime, no run binding. The harness finishes
	// leave the terminal-packet deliveries unaccepted; abort them so the
	// fixture is plain idle. The child is mid cold restore: its durable
	// generation finished terminal-idle, and its previous runtime was
	// released — the pre-install span, before the restored runtime publishes
	// to the live map.
	c.mu.Lock()
	tokens := make([]delegateDeliveryToken, 0, len(c.deliveries))
	for _, receipt := range c.deliveries {
		tokens = append(tokens, receipt.token)
	}
	c.mu.Unlock()
	for _, token := range tokens {
		if _, err := c.CompleteDelivery(token, false); err != nil {
			t.Fatalf("abort harness delivery: %v", err)
		}
	}
	c.mu.Lock()
	c.live["dlg_child"] = nil
	// The harness has no parent pump to consume the terminal-packet
	// delivery admissions its direct FinishGeneration calls create; drop
	// them to simulate the delivered state.
	c.deliveryClaims = nil
	c.mu.Unlock()
	c.mu.Lock()
	c.holdAttentionRestoreLocked("dlg_child")
	c.mu.Unlock()
	defer c.releaseAttentionRestoreHold("dlg_child")
	claim, _, err := c.ClaimIdleRuntimeRelease("dlg_parent")
	if err != nil {
		t.Fatalf("claim parent subtree with held child: %v", err)
	}
	if claim != nil {
		_ = c.AbortRuntimeReclamation(claim)
		t.Fatal("claim swept a subtree whose member is held mid cold restore; the hold must refuse before the live-entry check")
	}
}

// finishHarnessDelegateGeneration drives one harness delegate through a
// completed generation — reserve, commit, attach, admit, finish — leaving it
// durable terminal-idle with a published live runtime.
func finishHarnessDelegateGeneration(t *testing.T, c *delegateTreeController, actor delegateActor, id string) {
	t.Helper()
	lease := startHarnessDelegateGeneration(t, c, actor, id, &Session{})
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "fixture"}); err != nil {
		t.Fatalf("finish %s generation: %v", id, err)
	}
}

// newIdleReleaseTimerFixture owns the controller and fake clock the grace
// timer arms run on.
func newIdleReleaseTimerFixture(t *testing.T) (*delegateTreeController, *agenttest.FakeClock) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	return c, agenttest.NewFakeClock()
}

func newIdleReleaseTimerSession(c *delegateTreeController, fake *agenttest.FakeClock) *Session {
	return &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
}

// TestDelegateIdleRelease_CrossSessionArmReplacesPriorWindow pins the
// controller-side keying: a cold restore installs a new *Session for the same
// delegate, and the restored runtime's finalize must retire the window the
// previous runtime armed. Arming from two distinct sessions for one delegate
// leaves exactly one armed timer — the first session's handle stopped, not
// merely superseded at fire time — where a session-keyed map would leave both
// armed.
func TestDelegateIdleRelease_CrossSessionArmReplacesPriorWindow(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	timersBefore := fake.BlockedCount()
	newIdleReleaseTimerSession(c, fake).scheduleIdleRuntimeRelease(1)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("first arm parked %d grace timers, want 1", got)
	}
	newIdleReleaseTimerSession(c, fake).scheduleIdleRuntimeRelease(2)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("cross-session arm parked %d grace timers, want the single replaced one", got)
	}
}

// TestDelegateIdleRelease_TestOverrideSetsArmedDelay pins the test-only grace
// override at the arm site. The integration waits that rely on the override
// share testwait's 30s ceiling with the production default, so an arm that
// ignored the override would still pass them once the real default fired; the
// fake clock makes the armed delay itself observable. The callback must stay
// armed just short of the override and fire at it, which only holds when the
// arm reads the override rather than delegateIdleReleaseDelayDefault.
func TestDelegateIdleRelease_TestOverrideSetsArmedDelay(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	override := 250 * time.Millisecond
	s := newIdleReleaseTimerSession(c, fake)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateIdleReleaseDelay = &override
	})

	callbacksBefore := fake.PendingCallbacks()
	s.scheduleIdleRuntimeRelease(1)
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("arm parked %d grace callbacks, want 1", got)
	}
	fake.Advance(override - time.Millisecond)
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("grace callback fired %s before the override; want it still armed", time.Millisecond)
	}
	fake.Advance(time.Millisecond)
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 0 {
		t.Fatalf("grace callback still armed at the override; the arm did not use the override delay")
	}
}

// TestDelegateIdleRelease_StaleArmDoesNotDisplaceNewerGeneration pins the
// generation check in the timer swap: arming a timer and installing it are two
// steps, so an older retry paused between them can resume after a newer
// generation's finalize installed its own. The stale install must be
// rejected — the stale callback would decline on the generation guard and
// leave the newer generation with no grace timer at all — and the stale timer
// is the one stopped.
func TestDelegateIdleRelease_StaleArmDoesNotDisplaceNewerGeneration(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	s := newIdleReleaseTimerSession(c, fake)
	timersBefore := fake.BlockedCount()
	s.scheduleIdleRuntimeRelease(2)

	// The paused older retry (generation 1) completes its arm after the newer
	// generation installed its own. Its callback is the spy: it must never
	// fire, because the swap hands the stale timer back and the caller stops
	// it instead of displacing the newer generation's window.
	staleFired := false
	stale := fake.AfterFunc(time.Hour, func() { staleFired = true })
	displaced := c.swapIdleReleaseTimer("dlg_x", stale, 1, 99, new(atomic.Bool))
	if displaced == nil {
		t.Fatal("stale arm displaced nothing; the swap must hand a timer back for stopping")
	}
	if displaced != stale {
		t.Fatal("the swap handed the newer generation's timer back for stopping; a stale arm must not displace it")
	}
	displaced.Stop()
	fake.Advance(time.Hour + time.Second)
	fake.Drain()
	if staleFired {
		t.Fatal("a stale generation's arm displaced the newer generation's grace timer; the stale callback fired an hour later")
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("stale-arm probe left %d grace timers parked, want none after the advance", got)
	}
}

// TestDelegateIdleRelease_FiredTimerLeavesNoHandle pins the entry retirement:
// a fired callback drops its own installed handle, so the map never
// accumulates spent timer objects — each pinning its callback closure and the
// *Session it captures — for the life of the process.
func TestDelegateIdleRelease_FiredTimerLeavesNoHandle(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	s := newIdleReleaseTimerSession(c, fake)
	s.scheduleIdleRuntimeRelease(1)
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	fake.Drain()
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("fired grace timer left its handle installed; a spent timer must not pin its closure for the life of the process")
	}
}

// TestDelegateIdleRelease_CloseSweepsGraceTimers pins the shutdown sweep: a
// closing controller stops and drops every installed grace-timer handle, so
// the tree's teardown leaves no armed waiter and no retained closure behind.
func TestDelegateIdleRelease_CloseSweepsGraceTimers(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	s := newIdleReleaseTimerSession(c, fake)
	timersBefore := fake.BlockedCount()
	s.scheduleIdleRuntimeRelease(1)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("arm parked %d grace timers, want 1", got)
	}
	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("closing left %d grace timers parked on the clock, want the sweep to stop them", got)
	}
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("closing left a grace-timer handle installed")
	}
}

// TestDelegateIdleRelease_OlderSameGenerationArmDoesNotDisplaceRetry pins the
// arm-sequence clause: a same-generation arm paused between creating its
// timer and installing it must not displace a newer retry of the same
// generation — if the paused timer has already fired, the displacement would
// stop the live retry and install a spent handle, leaving the delegate with no
// grace window at all.
func TestDelegateIdleRelease_OlderSameGenerationArmDoesNotDisplaceRetry(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	timersBefore := fake.BlockedCount()
	// The newer same-generation retry installs first.
	newer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", newer, 7, 2, new(atomic.Bool)); displaced != nil {
		t.Fatalf("first install displaced a timer, want none outstanding")
	}
	// The older arm, paused between arming and installing, completes last. It
	// must get its own timer back — the live retry stays installed.
	older := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", older, 7, 1, new(atomic.Bool)); displaced != older {
		t.Fatal("an older same-generation arm displaced the live retry; the swap must hand the stale timer back for stopping")
	}
	older.Stop()
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("%d waiters parked after the stale arm stopped, want the newer retry alone", got)
	}
	c.mu.Lock()
	installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed.arm != 2 || installed.timer != newer {
		t.Fatalf("installed handle = %+v, want the newer retry (arm 2)", installed)
	}
}

// TestDelegateIdleRelease_ArmAfterCloseIsRejected pins the closing clause:
// the close's timer sweep empties the map exactly once, so an arm that
// reaches the swap after the sweep must be rejected — installing would arm a
// callback (and pin the *Session it captures) that no later close stops.
func TestDelegateIdleRelease_ArmAfterCloseIsRejected(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	timersBefore := fake.BlockedCount()
	timer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", timer, 7, 1, new(atomic.Bool)); displaced != timer {
		t.Fatal("a post-close arm installed; the swap must hand the timer back for stopping")
	}
	timer.Stop()
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("%d waiters remain after the post-close arm stopped", got)
	}
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("a post-close arm installed a handle the close's sweep will never reach")
	}
}

// TestDelegateIdleRelease_FiredArmIsNeverInstalled pins the spent-arm clause:
// the immediate-dispatch path (or any real preemption longer than the delay)
// can run the whole callback before the install step, and the callback's own
// retire found no entry to drop — installing would pin the spent closure for
// the life of the process, the exact leak the retirement exists to remove.
func TestDelegateIdleRelease_FiredArmIsNeverInstalled(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	timersBefore := fake.BlockedCount()
	spent := new(atomic.Bool)
	spent.Store(true)
	timer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", timer, 7, 1, spent); displaced != timer {
		t.Fatal("an already-fired arm installed; the swap must hand the spent timer back for stopping")
	}
	timer.Stop()
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("a spent timer was installed as the delegate's outstanding window")
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("%d waiters remain after the fired arm stopped", got)
	}
}

// TestDelegateIdleReleaseGenerationGuard pins the stale-timer contract: a
// grace timer stands down once any later generation has started or finalized,
// so an earlier generation's pending fire can never cut the newer
// generation's grace short.
func TestDelegateIdleReleaseGenerationGuard(t *testing.T) {
	c, _ := newIdleReleaseTimerFixture(t)
	seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
	if !c.idleReleaseGenerationCurrent("dlg_target", 1) {
		t.Fatal("guard rejected the generation whose finalize armed it")
	}
	if c.idleReleaseGenerationCurrent("dlg_target", 2) {
		t.Fatal("guard accepted a superseding generation")
	}
	if c.idleReleaseGenerationCurrent("dlg_missing", 1) {
		t.Fatal("guard accepted a missing delegate")
	}
}

// TestDelegateIdleRelease_ColdRestoreReopensItsScratch: a delegate's scratch is
// named in its root's tree, so the idle release keeps it and each cold restore
// of the delegate reopens that same directory with its files intact rather than
// minting a fresh one. Two release/restore cycles also pin that the first
// restored runtime's release leaves nothing that keeps the second from it.
func TestDelegateIdleRelease_ColdRestoreReopensItsScratch(t *testing.T) {
	// Not parallel: the sandboxed children mint their scratch under TMPDIR.
	t.Setenv("TMPDIR", t.TempDir())
	_, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done one") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("done two") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("done three") }))
	// Teardown completes after the resident pointer is cleared. Key its
	// completion by runtime, not session ID, which both restores reuse.
	var teardownMu sync.Mutex
	teardownDone := make(map[*Session]chan struct{})
	teardownDoneFor := func(runtime *Session) chan struct{} {
		teardownMu.Lock()
		defer teardownMu.Unlock()
		if teardownDone[runtime] == nil {
			teardownDone[runtime] = make(chan struct{})
		}
		return teardownDone[runtime]
	}
	shortGrace := 100 * time.Millisecond
	s := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, "scratch-continuity-*"),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:          true,
			minimalSystemPrompt:      true,
			noSyncJobStore:           true,
			sandboxProber:            sandboxtest.FakeProber{Facts: facts},
			delegateIdleReleaseDelay: &shortGrace,
			idleTeardownMemberSettled: func(runtime *Session) {
				done := teardownDoneFor(runtime)
				teardownMu.Lock()
				defer teardownMu.Unlock()
				select {
				case <-done: // a second settle of the same runtime
				default:
					close(done)
				}
			},
		},
	}))
	defer s.Close()
	tree := s.delegateController

	ctx := tripwireCtx(t)
	res := s.createDelegate(ctx, delegateArgs{Task: "own scratch", Sandbox: "workspace-write", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	child := s.subagents.get(res.ChildSessionID)
	if child == nil {
		t.Fatalf("subagent %s not found", res.ChildSessionID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("delegate run did not finish: %v", ctx.Err())
	}

	scratchDir := childScratchDir(t, child.sess)
	if want := filepath.Join("scratch", s.ID(), res.ChildSessionID); !filepath.IsAbs(scratchDir) || !strings.HasSuffix(scratchDir, want) {
		t.Fatalf("delegate scratch = %q, want it at %s in the root's tree", scratchDir, want)
	}
	artifact := filepath.Join(scratchDir, "artifact.txt")
	if err := os.WriteFile(artifact, []byte("durable"), 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	restoreAndCheck := func(label string, prev *subagent) *subagent {
		t.Helper()
		// The release follows the test's 100ms grace override.
		testwait.Until(t, "idle release of "+label, func() bool {
			tree.mu.Lock()
			released := tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
			tree.mu.Unlock()
			return released
		})
		// Pointer removal admits a racing cold restore while the old runtime
		// still holds its lease; that restore would fall back to a fresh
		// scratch. Wait for that exact runtime's teardown first.
		select {
		case <-teardownDoneFor(prev.sess):
		case <-time.After(15 * time.Second):
			t.Fatalf("idle teardown of %s did not finish", label)
		}
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer sendCancel()
		send := (delegateRuntime{owner: s}).send(sendCtx, res.DelegateID, "run "+label, 0).result
		if send.Err != nil {
			t.Fatalf("delegate_send after idle release (%s): %+v", label, send)
		}
		var restored *subagent
		testwait.Until(t, "cold-restored record for "+label, func() bool {
			restored = s.subagents.get(res.ChildSessionID)
			return restored != nil && restored != prev && restored.sess != nil
		})
		restored.mu.Lock()
		rdone := restored.done
		restored.mu.Unlock()
		select {
		case <-rdone:
		case <-sendCtx.Done():
			t.Fatalf("restored run (%s) did not finish: %v", label, sendCtx.Err())
		}
		if got := childScratchDir(t, restored.sess); filepath.Clean(got) != filepath.Clean(scratchDir) {
			t.Fatalf("restored delegate (%s) got scratch %q, want its own %q", label, got, scratchDir)
		}
		if data, err := os.ReadFile(artifact); err != nil || string(data) != "durable" {
			t.Fatalf("restored delegate (%s) lost its scratch file: read err = %v", label, err)
		}
		return restored
	}
	child = restoreAndCheck("first restore", child)
	_ = restoreAndCheck("second restore", child)
}

// childScratchDir is the scratch a delegate's own environment owns.
func childScratchDir(t *testing.T, sess *Session) string {
	t.Helper()
	local, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env is not a LocalExecutionEnvironment")
	}
	dir := local.SessionScratchDir()
	if dir == "" {
		t.Fatal("sandboxed child owns no scratch")
	}
	return dir
}

// ---------------------------------------------------------------------------
// delegateReconcileEvidenceMatchesState
// ---------------------------------------------------------------------------

func TestDelegateReconcileEvidenceMatchesState(t *testing.T) {
	t.Parallel()
	t.Run("matching", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
			"dlg_2": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}, "dlg_2": {}},
			attention: map[string][]string{"dlg_1": {}, "dlg_2": {}},
		}
		if !delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected match")
		}
	})
	t.Run("shell count mismatch", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}, "dlg_2": {}},
			attention: map[string][]string{"dlg_1": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for shell count mismatch")
		}
	})
	t.Run("attention count mismatch", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}},
			attention: map[string][]string{"dlg_1": {}, "dlg_2": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for attention count mismatch")
		}
	})
	t.Run("nil aggregate in state", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": nil,
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}},
			attention: map[string][]string{"dlg_1": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for nil aggregate")
		}
	})
	t.Run("missing shell evidence", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
			"dlg_2": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}},
			attention: map[string][]string{"dlg_1": {}, "dlg_2": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for missing shell evidence")
		}
	})
	t.Run("missing attention evidence", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
			"dlg_2": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}, "dlg_2": {}},
			attention: map[string][]string{"dlg_1": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for missing attention evidence")
		}
	})
	t.Run("both empty", func(t *testing.T) {
		if !delegateReconcileEvidenceMatchesState(delegateReconcileEvidence{}, delegatestore.State{}) {
			t.Fatalf("expected match for both empty")
		}
	})
}

func TestDelegateControllerRestartThreeLevelTreeIsProviderFree(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_grandchild", "dlg_child")
	restarted := reopenDelegateController(t, c, path)
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		if !restarted.durable[id].CurrentRunOpen {
			t.Fatalf("%s was reconciled before external evidence collection", id)
		}
	}
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		aggregate := restarted.durable[id]
		if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
			t.Fatalf("%s restart aggregate = %#v", id, aggregate)
		}
	}
	if len(restarted.live) != 0 {
		t.Fatalf("restart constructed live runtimes: %#v", restarted.live)
	}
}

func TestDelegateControllerRestartRepairsPreparedTerminalOnce(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	packet := delegateControllerReportedPacket("prepared")
	if _, _, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	if aggregate := restarted.durable["dlg_target"]; !aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseSettling {
		t.Fatalf("prepared run changed before Reconcile: %#v", aggregate)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	firstCount := countDelegateRunFinished(t, restarted, "dlg_target")
	if firstCount != 1 || restarted.durable["dlg_target"].LatestOutcome == nil || restarted.durable["dlg_target"].LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("prepared repair count=%d aggregate=%#v", firstCount, restarted.durable["dlg_target"])
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if got := countDelegateRunFinished(t, restarted, "dlg_target"); got != firstCount {
		t.Fatalf("run-finished count after second reconcile = %d, want %d", got, firstCount)
	}
}

// A run that failed and prepared its terminal packet, then lost its process
// before settling, keeps its cause through the restart's repair (#3327): the
// packet's metadata carries the error, and the repaired outcome has it.
func TestDelegateControllerRestartRepairKeepsAFailedRunsError(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	finish := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")})
	if _, _, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, finish.packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	outcome := restarted.durable["dlg_target"].LatestOutcome
	if outcome == nil || outcome.Status != delegatestore.OutcomeFailed || outcome.Error != "provider returned 500" {
		t.Fatalf("repaired outcome = %#v, want failed with the run's error", outcome)
	}
}

func TestDelegateControllerRestartCompletesStopBeforeAdmission(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if restarted.stop == nil || restarted.stop.requestSeq != requestSeq {
		t.Fatalf("restored stop = %#v, want request %d", restarted.stop, requestSeq)
	}
	if _, err := restarted.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart before reconcile = %v, want busy", err)
	}
	preRepairEvidence := emptyDelegateReconcileEvidence(restarted)
	if _, err := restarted.Reconcile(preRepairEvidence); err != nil {
		t.Fatalf("runtime-loss Reconcile: %v", err)
	}
	if restarted.stop == nil || restarted.durable["dlg_target"].CurrentRunOpen {
		t.Fatalf("runtime repair used pre-repair evidence to complete stop: stop=%#v aggregate=%#v", restarted.stop, restarted.durable["dlg_target"])
	}
	if _, err := restarted.Reconcile(preRepairEvidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("pre-repair evidence reuse error = %v, want busy", err)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("fresh Reconcile: %v", err)
	}
	if restarted.stop != nil || restarted.durable["dlg_target"].PendingStopSeq != 0 {
		t.Fatalf("restart stop remained pending: stop=%#v aggregate=%#v", restarted.stop, restarted.durable["dlg_target"])
	}
	if _, err := restarted.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("ReserveStart after completion: %v", err)
	}
}

func TestDelegateControllerReconcileRequiresExactEvidenceSnapshot(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	complete := emptyDelegateReconcileEvidence(c)
	tests := map[string]func(delegateReconcileEvidence) delegateReconcileEvidence{
		"missing shell": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			delete(e.shells, "dlg_target")
			return e
		},
		"missing attention": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			delete(e.attention, "dlg_target")
			return e
		},
		"extra shell": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			e.shells["dlg_extra"] = shellRuntimeLossEvidence{}
			return e
		},
		"extra attention": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			e.attention["dlg_extra"] = nil
			return e
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			evidence := delegateReconcileEvidence{
				evidenceVersion: complete.evidenceVersion,
				shells:          map[string]shellRuntimeLossEvidence{"dlg_target": {}},
				attention:       map[string][]string{"dlg_target": nil},
			}
			if _, err := c.Reconcile(mutate(evidence)); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("Reconcile error = %v, want exact-snapshot rejection", err)
			}
		})
	}
}

func TestDelegateControllerRestartAfterStoppedFinishDoesNotFinishTwice(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	before := countDelegateRunFinished(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := countDelegateRunFinished(t, restarted, "dlg_target"); got != before {
		t.Fatalf("restart finished stopped generation twice: before=%d after=%d", before, got)
	}
}

func TestDelegateControllerRestartPreservesStopAdmissionClassificationAfterRunClosure(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("retry restored StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.previousLifecycle != delegateLifecycleRunning || second.outcome != "cancelled_by_request" {
		t.Fatalf("restored stop classification = %#v, want request %d running/cancelled_by_request", second, first.requestSeq)
	}
}

func TestDelegateControllerRestartPreservesSubtreeStopAdmissionClassification(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")

	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if first.previousLifecycle != delegateLifecycleIdle || first.outcome != "cancelled_by_request" {
		t.Fatalf("stop classification = %#v, want idle/cancelled_by_request", first)
	}

	restarted := reopenDelegateController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("retry restored StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.previousLifecycle != delegateLifecycleIdle || second.outcome != "cancelled_by_request" {
		t.Fatalf("restored stop classification = %#v, want request %d idle/cancelled_by_request", second, first.requestSeq)
	}
}

func TestDelegateControllerRestartCleansAttentionWithoutRuntime(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-1")
	restarted := reopenDelegateController(t, c, path)
	requirements := restarted.ReconcileRequirements()
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, requirements)
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if got := evidence.attention["dlg_target"]; len(got) != 1 || got[0] != "attention-1" {
		t.Fatalf("pending attention = %#v", got)
	}
	plans, err := restarted.Reconcile(evidence)
	if err != nil || len(plans.attention) != 1 || plans.attention[0].runtime != nil {
		t.Fatalf("cold attention plans = %#v err=%v", plans.attention, err)
	}
	appendColdAttentionResolutionMarker(t, transcriptPath(restarted.stateDir, "child-dlg_target"), "child-dlg_target", "attention-1", attentionfold.Discarded, 0)
	if _, err := restarted.ReportAttentionResolved(requestSeq, evidence.evidenceVersion, "dlg_target", "attention-1", attentionfold.Discarded, nil); err != nil {
		t.Fatalf("ReportAttentionResolved: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect evidence: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	if restarted.stop != nil {
		t.Fatalf("stop remained after attention cleanup: %#v", restarted.stop)
	}
}

func TestDelegateControllerRestartRepairsDescendantShellBeforeStopCompletion(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	appendDelegateControllerStopRequest(t, c, "dlg_parent")
	shellPath := filepath.Join(jobsDir(c.stateDir, "child-dlg_child"), "jobs.jsonl")
	seedDelegateShellStoreAt(t, shellPath)
	restarted := reopenDelegateController(t, c, path)
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := restarted.Reconcile(evidence)
	if err != nil || len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v err=%v", plans.shellRepairs, err)
	}
	if restarted.stop == nil {
		t.Fatal("stop completed before shell repair")
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	if restarted.stop != nil {
		t.Fatalf("stop remained after shell repair: %#v", restarted.stop)
	}
}

func TestDelegateControllerReconcileRejectsStaleExternalEvidence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	evidence := emptyDelegateReconcileEvidence(c)
	plan := c.ReplayDeliveries()[0]
	token, admitted, err := c.BeginDelivery(plan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	if _, err := c.Reconcile(evidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("stale Reconcile error = %v, want busy", err)
	}
	if _, err := c.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
}

func TestDelegateControllerRestartPreservesOrderedDeliveries(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	plans := restarted.ReplayDeliveries()
	if len(plans) != 1 || plans[0].deliveryID != "dlg_target/delivery/1" {
		t.Fatalf("restart delivery head = %#v", plans)
	}
	token, admitted, err := restarted.BeginDelivery(plans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	next, err := restarted.CompleteDelivery(token, true)
	if err != nil || len(next.deliveries) != 1 || next.deliveries[0].deliveryID != "dlg_target/delivery/2" {
		t.Fatalf("next ordered delivery = %#v err=%v", next.deliveries, err)
	}
}

func TestDelegateControllerRestartDefersExternalStopDeliveryUntilCompletion(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if plans := restarted.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("delivery replayed before stop completion: %#v", plans)
	}
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("completion deliveries = %#v err=%v", plans.deliveries, err)
	}
}

func TestDelegateControllerRestartIdleStopFencesQueuedCoveredDelivery(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")
	appendDelegateControllerStopRequest(t, c, "dlg_parent")
	restarted := reopenDelegateController(t, c, path)
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.deliveries) != 0 || len(restarted.durable["dlg_child"].PendingDeliveries) != 0 {
		t.Fatalf("covered delivery survived restart stop: plans=%#v pending=%#v", plans.deliveries, restarted.durable["dlg_child"].PendingDeliveries)
	}
}

func TestDelegateControllerRestartCannotCollideStopOrDeliveryIdentity(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	firstSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("Reconcile: plans=%#v err=%v", plans.deliveries, err)
	}
	token, admitted, err := restarted.BeginDelivery(plans.deliveries[0])
	if err != nil || !admitted || token.deliveryID == "" || token.processID == 0 {
		t.Fatalf("delivery token = %#v admitted=%t err=%v", token, admitted, err)
	}
	if _, err := restarted.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("second StopSubtree: %v", err)
	}
	if second.requestSeq <= firstSeq {
		t.Fatalf("new stop seq = %d, want > %d", second.requestSeq, firstSeq)
	}
}

// TestReplayDeliveries covers the ReplayDeliveries method.
func TestReplayDeliveries(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	deliveries := c.ReplayDeliveries()
	// Should return empty slice for a delegate with no deliveries.
	if deliveries == nil {
		t.Fatal("expected non-nil slice")
	}
}

// Settlement recovery needs only the durable log, root identity and clock.
func reopenSettlingDelegateController(t *testing.T, c *delegateTreeController, path string) *delegateTreeController {
	t.Helper()
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{store: reopened, rootSessionID: "root-session", now: c.now})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	return restarted
}

func TestDelegateControllerCrashAfterNormalSettlementFinishesPreparedOnce(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenSettlingDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen || aggregate.PreparedTerminal != nil || len(aggregate.PendingDeliveries) != 1 {
		t.Fatalf("reconciled aggregate = %#v", aggregate)
	}
	raw := readDelegateControllerFile(t, path)
	if got := bytes.Count(raw, []byte(`"delegate_terminal_prepared"`)); got != 1 {
		t.Fatalf("terminal-prepared event count = %d, want 1\n%s", got, raw)
	}
}

func TestDelegateControllerCrashAfterReportedSettlementPreservesPacket(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	want := delegateControllerReportedPacket("accepted")
	if _, _, err := c.prepareSettlementForTest(lease, &want); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenSettlingDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, want) {
		t.Fatalf("reported crash delivery = %#v, want %#v", aggregate.PendingDeliveries, want)
	}
}

func TestDelegateControllerRestartFinishesEachPreparedPacketShape(t *testing.T) {
	tests := []struct {
		name            string
		packet          *delegatestore.TerminalPacket
		wantPacket      delegatestore.TerminalPacket
		wantOutcome     delegatestore.OutcomeStatus
		wantReason      string
		wantDisposition delegatestore.RunDisposition
	}{
		{
			name: "reported",
			packet: func() *delegatestore.TerminalPacket {
				packet := delegateControllerReportedPacket("accepted")
				return &packet
			}(),
			wantPacket:      delegateControllerReportedPacket("accepted"),
			wantOutcome:     delegatestore.OutcomeCompleted,
			wantDisposition: delegatestore.DispositionReported,
		},
		{
			name:            "missing terminal",
			wantPacket:      delegateMissingTerminalPacket(),
			wantOutcome:     delegatestore.OutcomeFailed,
			wantReason:      "missing_terminal",
			wantDisposition: delegatestore.DispositionTerminalError,
		},
		{
			name: "terminal error",
			packet: func() *delegatestore.TerminalPacket {
				packet := delegateTerminalErrorPacket("provider rejected request")
				return &packet
			}(),
			wantPacket:      delegateTerminalErrorPacket("provider rejected request"),
			wantOutcome:     delegatestore.OutcomeFailed,
			wantReason:      "terminal_error",
			wantDisposition: delegatestore.DispositionTerminalError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, path := newControllerWithRunningDelegate(t, "dlg_target")
			lease := delegateLease{delegateID: "dlg_target", generation: 1}
			if _, _, err := c.prepareSettlementForTest(lease, test.packet); err != nil {
				t.Fatalf("BeginRunFinalization: %v", err)
			}
			restarted := reopenSettlingDelegateController(t, c, path)
			if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			aggregate := restarted.durable["dlg_target"]
			if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != test.wantOutcome || aggregate.LatestOutcome.Reason != test.wantReason {
				t.Fatalf("restart outcome = %#v, want status=%q reason=%q", aggregate.LatestOutcome, test.wantOutcome, test.wantReason)
			}
			if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, test.wantPacket) {
				t.Fatalf("restart delivery = %#v, want packet %#v", aggregate.PendingDeliveries, test.wantPacket)
			}
			if finish := latestDelegateControllerRunFinished(t, restarted, "dlg_target"); finish.Disposition != test.wantDisposition {
				t.Fatalf("restart disposition = %q, want %q", finish.Disposition, test.wantDisposition)
			}
		})
	}
}

func TestDelegateControllerRestartStoppingFinishUsesCanonicalPacket(t *testing.T) {
	live, _ := newControllerWithRunningDelegate(t, "dlg_live")
	liveLease := delegateLease{delegateID: "dlg_live", generation: 1}
	liveDiagnostic := delegateControllerReportedPacket("live diagnostic")
	if _, _, err := live.prepareSettlementForTest(liveLease, &liveDiagnostic); err != nil {
		t.Fatalf("live BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, live, "dlg_live")
	if _, err := live.FinishGeneration(liveLease, delegateFinish{outcome: delegatestore.OutcomeCompleted}); err != nil {
		t.Fatalf("live FinishGeneration: %v", err)
	}
	liveAggregate := live.durable["dlg_live"]
	if len(liveAggregate.PendingDeliveries) != 1 {
		t.Fatalf("live pending deliveries = %#v, want one", liveAggregate.PendingDeliveries)
	}

	restarting, path := newControllerWithRunningDelegate(t, "dlg_restart")
	restartLease := delegateLease{delegateID: "dlg_restart", generation: 1}
	restartDiagnostic := delegateControllerReportedPacket("restart diagnostic")
	if _, _, err := restarting.prepareSettlementForTest(restartLease, &restartDiagnostic); err != nil {
		t.Fatalf("restart BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, restarting, "dlg_restart")
	restarted := reopenSettlingDelegateController(t, restarting, path)
	evidence := emptyDelegateReconcileEvidence(restarted)
	evidence.attention["dlg_restart"] = []string{"hold-stop-open"}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	restartedAggregate := restarted.durable["dlg_restart"]
	if len(restartedAggregate.PendingDeliveries) != 1 {
		t.Fatalf("restart pending deliveries = %#v, want one", restartedAggregate.PendingDeliveries)
	}
	if got, want := restartedAggregate.PendingDeliveries[0].Packet, liveAggregate.PendingDeliveries[0].Packet; !reflect.DeepEqual(got, want) {
		t.Fatalf("restart stopped packet = %#v, want live canonical packet %#v", got, want)
	}
	if !reflect.DeepEqual(liveAggregate.PreparedTerminal, &liveDiagnostic) || !reflect.DeepEqual(restartedAggregate.PreparedTerminal, &restartDiagnostic) {
		t.Fatalf("prepared diagnostics changed: live=%#v restart=%#v", liveAggregate.PreparedTerminal, restartedAggregate.PreparedTerminal)
	}
	for name, aggregate := range map[string]*delegatestore.Aggregate{"live": liveAggregate, "restart": restartedAggregate} {
		if aggregate.Phase != delegatestore.PhaseStopping || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || aggregate.LatestOutcome.Reason != "stopped_by_parent" {
			t.Fatalf("%s stopped aggregate = %#v", name, aggregate)
		}
	}
}

func TestDelegateControllerCrashBeforeCreateCommitLeavesNoChildArtifacts(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
	restarted := reopenDelegateController(t, c, path)
	if len(restarted.durable) != 0 || len(restarted.live) != 0 {
		t.Fatalf("pre-commit reservation survived restart: durable=%#v live=%#v", restarted.durable, restarted.live)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
}

func TestDelegateControllerCrashAfterCreateCommitReconcilesOwnedPartialArtifacts(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if got := c.durable[started.lease.delegateID].Descriptor; got.TranscriptRef != reservation.descriptor.TranscriptRef || got.WorkingDir != reservation.worktreePath {
		t.Fatalf("committed descriptor = %#v, want reserved deterministic paths", got)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable[started.lease.delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("reconciled aggregate = %#v, want idle closed run", aggregate)
	}
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
		t.Fatalf("reconciled outcome = %#v, want failed/runtime_lost", aggregate.LatestOutcome)
	}
	if aggregate.Descriptor.TranscriptRef != reservation.descriptor.TranscriptRef || aggregate.Descriptor.WorkingDir != reservation.worktreePath {
		t.Fatalf("reconciled descriptor lost path ownership: %#v", aggregate.Descriptor)
	}
	events, err := restarted.store.Load()
	if err != nil {
		t.Fatalf("Load restarted store: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold restarted store: %v", err)
	}
	if !reflect.DeepEqual(folded, restarted.durable) {
		t.Fatalf("persisted fold differs from controller durable:\n got %#v\nwant %#v", folded, restarted.durable)
	}
}

func assertDelegateControllerPathAbsent(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		t.Fatal("expected a deterministic non-empty path")
	}
	if _, err := os.Lstat(filepath.Clean(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path %s exists or has unexpected error: %v", path, err)
	}
}

func TestDelegateWatch_SendDuringHandoffRetry(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	clk := agenttest.NewFakeClock()
	f.root.clock = clk
	failAppendN(f.sourceJM, jobstore.EventWatchSendPending, 1)
	lease := leaseForRun("dlg_source", 1)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
	}
	reportFinalizeTailDone(t, f.controller, lease, f.source)
	// The root can't drain its own notifications until this send returns.
	updateSessionTestConfig(f.root, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			clk.Advance(delegateFinalizationWaitCeiling)
			clk.Drain()
		}
	})
	reservation, err := f.root.reserveStartAfterFinalization(t.Context(), rootDelegateActor(f.root.ID()), lease.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.controller.AbortStart(reservation); err != nil {
		t.Fatal(err)
	}
	log := loadJobStoreEvents(t, f.sourceJM)
	if len(log) != 3 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice || log[2].Kind != jobstore.EventWatchCleared {
		t.Fatalf("journal at admission = %+v", log)
	}
	if entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath); len(entries) != 0 {
		t.Fatalf("premature attention = %+v", entries)
	}
	plan := plans.deliveries[0]
	if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
		t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
	if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plan.deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(*log[1].WatchSend) {
		t.Fatalf("attention after drain = %+v", entries)
	}
}

func TestDelegateWatch_RunEndMissingReceiverTranscript(t *testing.T) {
	t.Parallel()
	for _, cut := range []string{"outcome", "pending"} {
		t.Run(cut, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			f.root.clock = agenttest.NewFakeClock()
			c := f.controller
			created := delegateControllerCreatedEvent("dlg_receiver", "dlg_source")
			desc := &created.Created.Descriptor
			desc.ResolvedModel, desc.ResolvedProfileID = "test-model", "test-profile"
			writeRawSessionMeta(t, schema.SessionMetaPath(c.stateDir, desc.ChildSessionID), schema.SessionMeta{ID: desc.ChildSessionID})
			c.mu.Lock()
			_, err := c.appendLocked(created)
			c.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			receiver := &Session{id: desc.ChildSessionID, owningDelegateID: created.DelegateID, delegateController: c}
			lease := leaseForRun("dlg_source", 1)
			binding := delegateWatchSourceBinding{runtime: f.source, lease: &lease}
			if _, err := receiver.configureStableWatchOnSource("parent", binding, requireDelegateWatchArgs(t)); err != nil {
				t.Fatal(err)
			}
			if cut == "outcome" {
				failAppendN(f.sourceJM, jobstore.EventWatchSendPending, 1)
			}
			plans, err := c.FinishGeneration(lease, delegateFinish{})
			if err != nil || len(plans.deliveries) != 1 {
				t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
			}
			plan := plans.deliveries[0]
			if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
				t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
			}
			f.bootstrapTwice(t)
			entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
			if len(entries) != 1 || entries[0].Turn.AttentionID != delegateAttentionID(plan.deliveryID) {
				t.Fatalf("root attention = %+v", entries)
			}
			log := loadJobStoreEvents(t, f.sourceJM)
			if len(log) != 4 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice ||
				log[1].WatchSend.ReceiverSessionID != receiver.ID() || !exactWatchSendEvent(log[3], jobstore.EventWatchSendDropped, *log[1].WatchSend) ||
				log[3].WatchSend.DiagnosticReason == "" || len(jobstore.FoldWatchSends(log).Pending) != 0 {
				t.Fatalf("missing receiver settlement = %+v", log)
			}
		})
	}
}

func TestDelegateWatch_RunEndJournalCuts(t *testing.T) {
	t.Parallel()
	for _, cut := range []struct {
		name      string
		fail      jobstore.EventKind
		rows      int
		published bool
	}{
		{"outcome", jobstore.EventWatchSendPending, 1, false},
		{"pending", jobstore.EventWatchCleared, 2, false},
		{"clear", "", 3, false},
		{"receiver_sync", jobstore.EventWatchSendDelivered, 3, true},
		{"ack", "", 4, true},
	} {
		t.Run(cut.name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			f.root.clock = agenttest.NewFakeClock() // Hold retries at the cut.
			cfg := f.onlyWatchConfig(t)
			key := jobstore.WatchSendKey{
				VisibleSessionID: f.source.ID(), WatchID: cfg.watchID, WatchGeneration: cfg.generation,
				WatchTarget: "self", ResolvedWatchedIdentity: cfg.sourceDelegateID, ResolvedSendTo: cfg.send.To,
			}
			if cut.fail == jobstore.EventWatchCleared {
				failWatchClearedAppends(f.sourceJM, errors.New("interrupt clear"))
			} else if cut.fail != "" {
				failAppendN(f.sourceJM, cut.fail, 1)
			}
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
			if err != nil || len(plans.deliveries) != 1 {
				t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
			}
			plan := plans.deliveries[0]
			if !cut.published {
				f.root.state = SessionProcessing
			}
			if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred == cut.published {
				t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
			}
			if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := f.root.closeAttachedTranscript(); err != nil {
				t.Fatal(err)
			}
			crashJobManager(t, f.sourceJM)
			crashJobManager(t, f.rootJM)
			seedBootstrapControllerJournal(t, f)

			matchesNotice := func(send *jobstore.WatchSendState) bool {
				return send != nil && send.Key == key && send.EndNotice && send.StableReceiver &&
					send.SourceDelegateID == lease.delegateID && send.SourceDelegateGeneration == lease.generation &&
					send.ReceiverSessionID == f.root.ID() && send.ReceiverDelegateID == ""
			}
			var notice jobstore.WatchSendState
			check := func(rows int, published bool) {
				t.Helper()
				journal := loadJobStoreEvents(t, f.sourceJM)
				if len(journal) != rows || journal[0].Kind != jobstore.EventWatchRegistered {
					t.Fatalf("want %d source rows, got %+v", rows, journal)
				}
				if rows >= 2 {
					pending := journal[1].WatchSend
					if journal[1].Kind != jobstore.EventWatchSendPending || !matchesNotice(pending) || pending.DeliveryID == "" || pending.UpdateSeq != 1 {
						t.Fatalf("pending = %+v, want key %+v", pending, key)
					}
					if notice.DeliveryID != "" && pending.DeliveryID != notice.DeliveryID {
						t.Fatalf("replaced %s with %s", notice.DeliveryID, pending.DeliveryID)
					}
					notice = *pending
				}
				if rows >= 3 {
					cleared := journal[2]
					if cleared.Kind != jobstore.EventWatchCleared || cleared.WatchID != cfg.watchID || cleared.Watch == nil ||
						cleared.Watch.Generation != cfg.generation || cleared.Watch.EndReason != "auto_removed_terminal" {
						t.Fatalf("clear = %+v", cleared)
					}
				}
				if rows == 4 && (!exactWatchSendEvent(journal[3], jobstore.EventWatchSendDelivered, notice) ||
					!matchesNotice(journal[3].WatchSend) || len(jobstore.FoldWatchSends(journal).Pending) != 0) {
					t.Fatalf("settlement = %+v, want %+v", journal[3].WatchSend, notice)
				}
				var got, want []string
				for _, entry := range readAttentionTranscriptEntries(t, f.rootTranscriptPath) {
					got = append(got, entry.Turn.AttentionID)
				}
				if published {
					want = []string{delegateAttentionID(plan.deliveryID), watch.StableAttentionID(notice)}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("receiver attention = %q, want %q", got, want)
				}
			}
			check(cut.rows, cut.published)
			for range 2 {
				root := &Session{id: f.root.ID(), stateDir: f.controller.stateDir, state: SessionIdle}
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatal(err)
				}
				writer, entries, err := transcript.OpenWriterForSession(f.rootTranscriptPath, root.ID())
				if err != nil {
					t.Fatal(err)
				}
				root.attachTranscript(writer, transcript.EntriesOf(entries))
				if err := root.flushPendingDelegateDeliveries(); err != nil {
					t.Fatal(err)
				}
				if err := root.drainPendingWatchSends(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := len(root.delegateController.watchRunEnds); got != 0 {
					t.Errorf("retained %d watch run owners after drain", got)
				}
				if err := root.closeAttachedTranscript(); err != nil {
					t.Fatal(err)
				}
				if err := root.delegateController.store.Close(); err != nil {
					t.Fatal(err)
				}
				check(4, true)
			}
		})
	}
}

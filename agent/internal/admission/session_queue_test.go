package admission_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// Closing and joining the reader makes even transient queue changes observable.
func interruptClaimSession(t *testing.T) (*agent.Session, func() [][]string) {
	t.Helper()
	sess, _ := newAdmissionSession(t, t.TempDir())
	var published [][]string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if data, ok := ev.Data.(events.QueueChangedData); ok {
				published = append(published, slices.Clone(data.Preview))
			}
		}
	}()
	closeSession := sync.OnceFunc(func() {
		sess.Close()
		<-done
	})
	t.Cleanup(closeSession)
	for _, text := range []string{"alpha", "bravo"} {
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue-" + text,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return sess, func() [][]string {
		closeSession()
		return published
	}
}

// interruptedTurnContext returns the context an interrupted turn runs under,
// wired the way cmd/evener serve wires it (a marked turn context with a
// next-turn factory). rootLive=false cancels the root as well, which is what
// makes the drain unavailable: interruptDrainConfig refuses a root that is
// already done, and that refusal is the branch that used to restore the head.
func interruptedTurnContext(t *testing.T, rootLive bool) context.Context {
	t.Helper()
	root, cancelRoot := context.WithCancel(context.Background())
	t.Cleanup(cancelRoot)
	turnCtx, cancelTurn := context.WithCancel(root)
	t.Cleanup(cancelTurn)
	var nextCtx func(context.Context) (context.Context, context.CancelFunc)
	nextCtx = func(parent context.Context) (context.Context, context.CancelFunc) {
		next, cancel := context.WithCancel(parent)
		t.Cleanup(cancel)
		return agent.WithQueuedInputDrainOnInterruptHandler(next, root, nextCtx), cancel
	}
	marked := agent.WithQueuedInputDrainOnInterruptHandler(turnCtx, root, nextCtx)
	cancelTurn()
	if !rootLive {
		cancelRoot()
	}
	return marked
}

// An interrupted turn that cannot run the head must leave the durable queue
// untouched, so a racing compare-and-commit cannot see a transient claim.
func TestUndrainableInterruptMakesNoDurableQueueTransition(t *testing.T) {
	t.Parallel()
	sess, publishedQueues := interruptClaimSession(t)

	before, _ := sess.ClientMutationProjection()
	if before.Depth != 2 {
		t.Fatalf("durable queue depth before the interrupt = %d, want 2; this test is not in the state it means to be", before.Depth)
	}

	// The drain is unavailable (dead root), so the recovery reaches the branch
	// that used to pop the head and push it back.
	_, _ = sess.ProcessInput(interruptedTurnContext(t, false), "interrupted turn", nil)

	after, _ := sess.ClientMutationProjection()
	if len(after.IDs) != 2 || after.IDs[0] != before.IDs[0] || after.IDs[1] != before.IDs[1] {
		t.Fatalf("durable queue after the interrupt = %#v, want %#v unchanged", after.IDs, before.IDs)
	}
	if after.Revision != before.Revision {
		t.Errorf("the queue revision moved from %d to %d across an interrupt that consumed nothing",
			before.Revision, after.Revision)
	}

	// The revision assertion proves no phantom state was durably committed;
	// this proves no client was told one existed. "bravo alone" is the phantom
	// by name: it is the queue with the head claimed and not yet returned, and
	// it is the state a turn/promoteQueuedAsSteer naming index 0 would land on.
	for _, preview := range publishedQueues() {
		if len(preview) == 1 && preview[0] == "bravo" {
			t.Errorf("the queue state %#v reached clients during the interrupt: a promote naming index 0 against it steers \"bravo\", which no client ever saw at index 0", preview)
		}
	}
}

// TestDrainableInterruptClaimsQueueHeadInOneDurableTransition is the other half
// of the contract, and guards the obvious wrong fix: a recovery that closes the
// window by never draining at all. A live root means the head runs, and it must
// cost exactly one durable commit.
func TestDrainableInterruptClaimsQueueHeadInOneDurableTransition(t *testing.T) {
	t.Parallel()
	sess, _ := interruptClaimSession(t)

	before, _ := sess.ClientMutationProjection()
	if before.Depth != 2 {
		t.Fatalf("durable queue depth before the interrupt = %d, want 2", before.Depth)
	}

	_, _ = sess.ProcessInput(interruptedTurnContext(t, true), "interrupted turn", nil)

	after, _ := sess.ClientMutationProjection()
	if len(after.IDs) != 1 || after.IDs[0] != before.IDs[1] {
		t.Fatalf("durable queue after the drain = %#v, want only %q: the interrupted turn must run the head it claimed", after.IDs, before.IDs[1])
	}
	if after.Revision != before.Revision+1 {
		t.Fatalf("the drain cost %d durable queue transitions (revision %d -> %d), want exactly 1: claiming the head is one commit, and any second commit is a state a racing promote can sample",
			after.Revision-before.Revision, before.Revision, after.Revision)
	}
}

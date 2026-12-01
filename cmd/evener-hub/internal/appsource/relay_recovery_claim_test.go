package appsource

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// withRelaySessionLock runs f as one critical section on the session.
func withRelaySessionLock(session *relaySession, f func()) {
	session.mu.Lock()
	defer session.mu.Unlock()
	f()
}

// Recovery holds one session-wide claim for exactly as long as it has a plan to
// execute. A read that fails while the claim is held leaves its target to the
// running pass, so a pass that plans nothing must retire the claim as it plans:
// otherwise the failed read records a target through the claim, the pass
// returns having read nothing, and the relay never redials (#8092).
func TestRecoveryClaimRetiresWithThePlanThatFoundNothing(t *testing.T) {
	session := newRelaySessionForTest()

	var claimed, second, retiring bool
	var plan []appwire.ThreadReadParams
	withRelaySessionLock(session, func() {
		claimed = session.claimRecoveryLocked()
		second = session.claimRecoveryLocked()
		plan, retiring = session.planRecoveryLocked()
	})
	if !claimed {
		t.Fatal("an idle session must run the pass its caller claimed")
	}
	if second {
		t.Fatal("a second caller must not start a pass beside the running one")
	}
	if len(plan) != 0 {
		t.Fatalf("a session with no recorded target planned %d reads", len(plan))
	}
	if !retiring {
		t.Fatal("a pass that planned nothing must retire with its plan")
	}

	// The read that failed while the pass planned records its target now, and
	// recording it also claims the pass that redials it.
	var start bool
	withRelaySessionLock(session, func() {
		session.listeners[1] = &relayListener{}
		start = session.recordRecoveryTargetLocked(appwire.ThreadReadParams{Ref: "local:thread-1"})
	})
	if !start {
		t.Fatal("the read that recorded the target must start a pass of its own")
	}
	withRelaySessionLock(session, func() {
		plan, _ = session.planRecoveryLocked()
	})
	if len(plan) != 1 || plan[0].Ref != "local:thread-1" {
		t.Fatalf("recovery planned %+v, want the target the failed read recorded", plan)
	}
}

// A failed read that finds the claim retired starts its pass in the same step
// that records its target, so a pass that has already planned nothing cannot
// leave the target waiting for an unrelated poke.
func TestFailedRelayReadStartsRecoveryAfterAnEmptyPlanPass(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	var (
		dialMu   sync.Mutex
		refusing = true
	)
	scripted := relayTestDial(daemon)
	source.dial = func(ctx context.Context, endpoint string, client *http.Client, header http.Header) (appwire.Transport, error) {
		dialMu.Lock()
		refuse := refusing
		dialMu.Unlock()
		if refuse {
			return nil, errors.New("daemon refused the dial")
		}
		return scripted(ctx, endpoint, client, header)
	}
	params := appwire.ThreadReadParams{Ref: "local:thread-1"}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("acquire relay session: %v", err)
	}
	session := lease.(*relaySessionLease).session
	if _, err := session.listen(t.Context(), lease.(*relaySessionLease).id); err != nil {
		t.Fatalf("listen: %v", err)
	}

	// A pass runs and plans nothing, retiring before the read records anything.
	withRelaySessionLock(session, func() {
		session.recovering = true
	})
	session.recoverCanonicalFeed()
	var recovering bool
	withRelaySessionLock(session, func() {
		recovering = session.recovering
	})
	if recovering {
		t.Fatal("a pass that planned nothing kept the claim")
	}

	// The read fails before a connection exists: it records its target.
	_, readErr := lease.Read(t.Context(), params)
	if readErr == nil {
		t.Fatal("the refused dial must fail the read")
	}
	dialMu.Lock()
	refusing = false
	dialMu.Unlock()

	// The pass the read claimed must redial the target it recorded.
	select {
	case call := <-daemon.reads:
		if call.request.Method != appwire.MethodThreadRead {
			t.Fatalf("recovery issued %s, want %s", call.request.Method, appwire.MethodThreadRead)
		}
		call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "resumed"))
	case <-time.After(5 * time.Second):
		t.Fatal("recovery never redialed the target the failed read recorded")
	}
}

// A target recorded while a pass is executing its plan must not be dropped: the
// pass owes it another plan instead of retiring the claim.
func TestRecoveryPassReplansForATargetRecordedWhileItRan(t *testing.T) {
	session := newRelaySessionForTest()

	var plan []appwire.ThreadReadParams
	var retiring bool
	withRelaySessionLock(session, func() {
		session.claimRecoveryLocked()
		session.readParams = appwire.ThreadReadParams{Ref: "local:thread-1"}
		plan, retiring = session.planRecoveryLocked()
	})
	if retiring || len(plan) != 1 || plan[0].Ref != "local:thread-1" {
		t.Fatalf("pass planned %+v (retiring=%v), want the stored target", plan, retiring)
	}

	// While the pass reads that target, another read fails and records one.
	var again bool
	withRelaySessionLock(session, func() {
		session.recordRecoveryTargetLocked(appwire.ThreadReadParams{Ref: "local:thread-2"})
		again = session.retireRecoveryLocked()
	})
	if !again {
		t.Fatal("a pass must re-plan when a read recorded a target while it ran")
	}
	withRelaySessionLock(session, func() {
		plan, _ = session.planRecoveryLocked()
	})
	if len(plan) != 1 || plan[0].Ref != "local:thread-2" {
		t.Fatalf("re-plan produced %+v, want the target recorded during the pass", plan)
	}
}

// A pass that finishes its plan with nothing recorded since releases the claim,
// so the next session-wide poke starts a fresh pass.
func TestRecoveryPassRetiresItsClaimWhenNothingWasRecorded(t *testing.T) {
	session := newRelaySessionForTest()

	var retiring, again, reclaimed bool
	withRelaySessionLock(session, func() {
		session.claimRecoveryLocked()
		session.readParams = appwire.ThreadReadParams{Ref: "local:thread-1"}
		_, retiring = session.planRecoveryLocked()
		if retiring {
			return
		}
		again = session.retireRecoveryLocked()
		reclaimed = session.claimRecoveryLocked()
	})
	if retiring {
		t.Fatal("a recorded target must plan a read")
	}
	if again {
		t.Fatal("a pass with nothing recorded since its plan must not re-plan")
	}
	if !reclaimed {
		t.Fatal("a completed pass must release the claim")
	}
}

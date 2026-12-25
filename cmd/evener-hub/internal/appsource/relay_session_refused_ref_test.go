package appsource

import (
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

const (
	refusedRefParent = "local:thread-1"
	refusedRefChild  = "local:sess_child"
	// refusedRefRounds spans several retries at the longest recovery backoff.
	refusedRefRounds = time.Minute
	// refusedRefClientDelay places a client's re-read after the recovery pass
	// that announced the resync and before the first retry.
	refusedRefClientDelay = 10 * time.Millisecond
)

// refusedRefFixture is one relay session with a subscribed parent and a
// subscribed child whose reads the scripted daemon can refuse. Its listener
// answers every parent resync with another read of the parent, as an open
// client does. It runs inside a synctest bubble.
type refusedRefFixture struct {
	mu          sync.Mutex
	refuseChild bool
	transport   *scriptedAppwireTransport
	reads       map[string]int
	resyncs     map[string]int
}

// newRefusedRefFixture subscribes both refs, lastRead being the one read last,
// and returns once the session is quiet.
func newRefusedRefFixture(t *testing.T, lastRead string) *refusedRefFixture {
	t.Helper()
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	f := &refusedRefFixture{reads: map[string]int{}, resyncs: map[string]int{}}
	go func() {
		for {
			select {
			case <-t.Context().Done():
				return
			case call := <-daemon.reads:
				f.answer(t, call)
			}
		}
	}()

	lease, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: refusedRefParent})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	deliveries, err := lease.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	read := func(ref string) error {
		result, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true})
		if err == nil {
			result.Handoff.Commit()
		}
		return err
	}
	go func() {
		for delivery := range deliveries {
			ref := f.recordDelivery(t, delivery.Notification)
			delivery.Acknowledge()
			if ref == refusedRefParent {
				// The connection can end under this read; the resync that
				// follows asks for it again.
				go func() {
					time.Sleep(refusedRefClientDelay)
					_ = read(refusedRefParent)
				}()
			}
		}
	}()

	for _, ref := range []string{refusedRefParent, refusedRefChild, lastRead} {
		if err := read(ref); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Wait()
	return f
}

func (f *refusedRefFixture) answer(t *testing.T, call relayReadCall) {
	var params appwire.ThreadReadParams
	if err := json.Unmarshal(call.request.Params, &params); err != nil {
		t.Error(err)
		return
	}
	f.mu.Lock()
	f.reads[params.Ref]++
	f.transport = call.transport
	refuse := params.Ref == refusedRefChild && f.refuseChild
	f.mu.Unlock()
	switch {
	case refuse:
		call.transport.recv <- appwire.ErrorMessage(call.request.ID, appwire.SessionUnavailable("refused"))
	case params.Ref == refusedRefChild:
		response := relaySnapshot("sess_child", "child")
		response.Thread.Evener.Kind = "subagent"
		call.transport.recv <- appwire.ResponseMessage(call.request.ID, response)
	default:
		call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "parent"))
	}
}

// recordDelivery counts a resync and returns the ref it names.
func (f *refusedRefFixture) recordDelivery(t *testing.T, notification appwire.Notification) string {
	if notification.Method != appwire.NotifyEvenerThreadResync {
		return ""
	}
	var params appwire.ThreadResyncParams
	if err := json.Unmarshal(notification.Params, &params); err != nil {
		t.Error(err)
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resyncs[params.Ref]++
	return params.Ref
}

func (f *refusedRefFixture) setRefuseChild(refuse bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuseChild = refuse
}

func (f *refusedRefFixture) replaceConnection(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	transport := f.transport
	f.mu.Unlock()
	if err := transport.Close(); err != nil {
		t.Fatal(err)
	}
}

// settle lets several backoff rounds pass and returns the counts so far.
func (f *refusedRefFixture) settle() (parentReads, childReads, parentResyncs, childResyncs int) {
	time.Sleep(refusedRefRounds)
	synctest.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[refusedRefParent], f.reads[refusedRefChild], f.resyncs[refusedRefParent], f.resyncs[refusedRefChild]
}

// TestRelaySessionRefusedRefDoesNotRepeatOtherRefsRecovery pins that recovery
// resumes each demanded ref on its own: a ref the daemon keeps refusing is
// retried without re-reading or re-announcing the ref that already resumed,
// whichever of them recovery reads first, and resumes once it is served.
func TestRelaySessionRefusedRefDoesNotRepeatOtherRefsRecovery(t *testing.T) {
	for name, lastRead := range map[string]string{
		"parent read first":      refusedRefParent,
		"refused ref read first": refusedRefChild,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRefusedRefFixture(t, lastRead)
				f.setRefuseChild(true)
				f.replaceConnection(t)

				parentReads, childReads, parentResyncs, childResyncs := f.settle()
				if parentResyncs != 1 {
					t.Fatalf("parent resyncs after one replacement = %d, want 1", parentResyncs)
				}
				laterParentReads, laterChildReads, laterParentResyncs, laterChildResyncs := f.settle()
				if laterParentResyncs != parentResyncs || laterParentReads != parentReads {
					t.Fatalf("retries of the refused ref reached the parent: resyncs %d -> %d, reads %d -> %d",
						parentResyncs, laterParentResyncs, parentReads, laterParentReads)
				}
				if laterChildResyncs != childResyncs {
					t.Fatalf("refused ref resyncs %d -> %d while refused", childResyncs, laterChildResyncs)
				}
				if laterChildReads-childReads < 2 {
					t.Fatalf("refused ref reads %d -> %d, want it still retried", childReads, laterChildReads)
				}

				f.setRefuseChild(false)
				_, servedChildReads, servedParentResyncs, servedChildResyncs := f.settle()
				if servedChildReads != laterChildReads+1 || servedChildResyncs != laterChildResyncs+1 {
					t.Fatalf("served ref: reads %d -> %d, resyncs %d -> %d, want one more of each",
						laterChildReads, servedChildReads, laterChildResyncs, servedChildResyncs)
				}
				if servedParentResyncs != 1 {
					t.Fatalf("parent resyncs after the refused ref resumed = %d, want 1", servedParentResyncs)
				}
			})
		})
	}
}

// TestRelaySessionReplacementDuringRefusedRefRetriesResyncsAgain pins that a
// connection replaced while a refused ref is being retried is announced to the
// ref that had already resumed on the connection before it.
func TestRelaySessionReplacementDuringRefusedRefRetriesResyncsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRefusedRefFixture(t, refusedRefParent)
		f.setRefuseChild(true)
		for replacements := 1; replacements <= 3; replacements++ {
			f.replaceConnection(t)
			if _, _, parentResyncs, _ := f.settle(); parentResyncs != replacements {
				t.Fatalf("parent resyncs after %d replacements = %d", replacements, parentResyncs)
			}
		}

		f.setRefuseChild(false)
		_, childReads, parentResyncs, childResyncs := f.settle()
		if parentResyncs != 3 || childResyncs == 0 {
			t.Fatalf("after the refused ref was served: parent resyncs %d, its own %d", parentResyncs, childResyncs)
		}
		if _, laterChildReads, _, _ := f.settle(); laterChildReads != childReads {
			t.Fatalf("resumed ref reads %d -> %d, want recovery finished", childReads, laterChildReads)
		}
	})
}

// TestRelaySessionReleasedRefusedRefEndsItsRecovery pins that recovery stops
// asking for a refused ref once no lease wants it.
func TestRelaySessionReleasedRefusedRefEndsItsRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
		f := &refusedRefFixture{reads: map[string]int{}, resyncs: map[string]int{}}
		go func() {
			for {
				select {
				case <-t.Context().Done():
					return
				case <-daemon.unsubscribes:
				case call := <-daemon.reads:
					f.answer(t, call)
				}
			}
		}()
		leases := map[string]RelaySessionLease{}
		for _, ref := range []string{refusedRefParent, refusedRefChild} {
			// A child's own lease shares its parent's session.
			lease, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: refusedRefParent})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lease.Close)
			leases[ref] = lease
			result, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true})
			if err != nil {
				t.Fatal(err)
			}
			result.Handoff.Commit()
		}
		deliveries, err := leases[refusedRefParent].Listen(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for delivery := range deliveries {
				delivery.Acknowledge()
			}
		}()

		f.setRefuseChild(true)
		f.replaceConnection(t)
		f.settle()
		leases[refusedRefChild].Close()
		_, childReads, _, _ := f.settle()
		if _, laterChildReads, _, _ := f.settle(); laterChildReads != childReads {
			t.Fatalf("released ref reads %d -> %d, want none", childReads, laterChildReads)
		}
	})
}

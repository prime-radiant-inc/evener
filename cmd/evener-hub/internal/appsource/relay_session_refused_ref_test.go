package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

const (
	refusedRefParent = "local:thread-1"
	refusedRefChild  = "local:sess_child"
	refusedRefOther  = "local:sess_other"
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
	mu      sync.Mutex
	refused map[string]bool
	// hangUp ends the connection under the next refused read.
	hangUp    bool
	transport *scriptedAppwireTransport
	reads     map[string]int
	resyncs   map[string]int
	source    *LocalDaemonSource
	lease     RelaySessionLease
}

// newRefusedRefFixture subscribes both refs, lastRead being the one read last,
// and returns once the session is quiet.
func newRefusedRefFixture(t *testing.T, lastRead string) *refusedRefFixture {
	t.Helper()
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	f := &refusedRefFixture{refused: map[string]bool{}, reads: map[string]int{}, resyncs: map[string]int{}, source: source}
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

	lease, err := source.acquireRelaySession(appwire.ThreadReadParams{Ref: refusedRefParent})
	if err != nil {
		t.Fatal(err)
	}
	// The test's bubble ends with its goroutines, so the client's end with the
	// lease, also one that still waits to read.
	var client sync.WaitGroup
	t.Cleanup(client.Wait)
	t.Cleanup(lease.Close)
	f.lease = lease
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
	client.Go(func() {
		for delivery := range deliveries {
			ref := f.recordDelivery(t, delivery.Notification)
			delivery.Acknowledge()
			if ref == refusedRefParent {
				// The connection can end under this read; the resync that
				// follows asks for it again.
				client.Go(func() {
					time.Sleep(refusedRefClientDelay)
					_ = read(refusedRefParent)
				})
			}
		}
	})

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
	refuse := f.refused[params.Ref]
	hangUp := refuse && f.hangUp
	if hangUp {
		f.hangUp = false
	}
	f.mu.Unlock()
	switch {
	case hangUp:
		_ = call.transport.Close()
	case refuse:
		call.transport.recv <- appwire.ErrorMessage(call.request.ID, appwire.SessionUnavailable("refused"))
	case params.Ref == refusedRefChild || params.Ref == refusedRefOther:
		response := relaySnapshot(strings.TrimPrefix(params.Ref, "local:"), "child")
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

func (f *refusedRefFixture) setRefused(ref string, refuse bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[ref] = refuse
}

func (f *refusedRefFixture) readsOf(ref string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[ref]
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
				f.setRefused(refusedRefChild, true)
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

				f.setRefused(refusedRefChild, false)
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
		f.setRefused(refusedRefChild, true)
		for replacements := 1; replacements <= 3; replacements++ {
			f.replaceConnection(t)
			if _, _, parentResyncs, _ := f.settle(); parentResyncs != replacements {
				t.Fatalf("parent resyncs after %d replacements = %d", replacements, parentResyncs)
			}
		}

		f.setRefused(refusedRefChild, false)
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
		f := newRefusedRefFixture(t, refusedRefParent)
		// A subagent's own lease shares its parent's session.
		lease, err := f.source.acquireRelaySession(appwire.ThreadReadParams{Ref: refusedRefParent})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Close)
		result, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: refusedRefOther, Subscribe: true})
		if err != nil {
			t.Fatal(err)
		}
		result.Handoff.Commit()

		f.setRefused(refusedRefOther, true)
		f.replaceConnection(t)
		f.settle()
		retried := f.readsOf(refusedRefOther)
		f.settle()
		if later := f.readsOf(refusedRefOther); later == retried {
			t.Fatalf("reads of the refused ref = %d, want it retried while its lease lives", later)
		}
		lease.Close()
		f.settle()
		released := f.readsOf(refusedRefOther)
		f.settle()
		if later := f.readsOf(refusedRefOther); later != released {
			t.Fatalf("released ref reads %d -> %d, want none", released, later)
		}
	})
}

// TestRelaySessionUndemandedRefusedRefEndsItsRecovery pins that recovery reads
// a refused target nobody subscribed to once, although it was the last one read.
func TestRelaySessionUndemandedRefusedRefEndsItsRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRefusedRefFixture(t, refusedRefParent)
		result, err := f.lease.Read(t.Context(), appwire.ThreadReadParams{Ref: refusedRefOther})
		if err != nil {
			t.Fatal(err)
		}
		result.Handoff.Commit()
		f.setRefused(refusedRefOther, true)
		f.replaceConnection(t)

		f.settle()
		reads := f.readsOf(refusedRefOther)
		if reads != 2 {
			t.Fatalf("reads of the target nobody subscribed to = %d, want the client's and one of recovery's", reads)
		}
		f.settle()
		if later := f.readsOf(refusedRefOther); later != reads {
			t.Fatalf("reads of the target nobody subscribed to %d -> %d, want no retry", reads, later)
		}
		session := f.lease.(*relaySessionLease).session
		var recovering bool
		withRelaySessionLock(session, func() { recovering = session.recovering })
		if recovering {
			t.Fatal("recovery still runs with nothing left to resume")
		}
	})
}

// TestRelaySessionReplacementRestartsTheRefusedRefBackoff pins that a replaced
// connection is a new daemon to ask: it is asked at once, however long recovery
// was about to wait, and its first refusals are retried as quickly as those of
// the connection before it were at first.
func TestRelaySessionReplacementRestartsTheRefusedRefBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRefusedRefFixture(t, refusedRefParent)
		f.setRefused(refusedRefChild, true)
		retriesInFirstSecond := func() int {
			t.Helper()
			before := f.readsOf(refusedRefChild)
			f.replaceConnection(t)
			synctest.Wait()
			first := f.readsOf(refusedRefChild)
			if first == before {
				t.Fatal("recovery did not ask the new connection at once")
			}
			time.Sleep(time.Second)
			return f.readsOf(refusedRefChild) - first
		}
		want := retriesInFirstSecond()
		if want < 2 {
			t.Fatalf("retries in the first second = %d, want the short end of the backoff", want)
		}
		f.settle()
		if got := retriesInFirstSecond(); got < 2 {
			t.Fatalf("retries in the first second after another replacement = %d, want %d as at first", got, want)
		}
	})
}

// TestRelaySessionFailedDialsDoNotSlowTheRefusedRefRetries pins that the dials
// that failed before a connection worked count for the dials alone: a ref the
// new daemon refuses is retried after the shortest wait.
func TestRelaySessionFailedDialsDoNotSlowTheRefusedRefRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			failedDials = 6
			shortest    = 100 * time.Millisecond
		)
		f := newRefusedRefFixture(t, refusedRefParent)
		dial := f.source.dial
		var dials atomic.Int32
		f.source.dial = func(ctx context.Context, endpoint string, client *http.Client, header http.Header) (appwire.Transport, error) {
			if dials.Add(1) <= failedDials {
				return nil, errors.New("the daemon is not back yet")
			}
			return dial(ctx, endpoint, client, header)
		}
		f.setRefused(refusedRefChild, true)
		before := f.readsOf(refusedRefChild)
		f.replaceConnection(t)
		waited := time.Duration(0)
		for f.readsOf(refusedRefChild) == before {
			if waited > refusedRefRounds {
				t.Fatal("recovery did not reach the daemon that came back")
			}
			time.Sleep(refusedRefClientDelay)
			synctest.Wait()
			waited += refusedRefClientDelay
		}
		if waited < 2*failedDials*shortest {
			t.Fatalf("%d dials failed within %v, want growing waits between them", failedDials, waited)
		}

		first := f.readsOf(refusedRefChild)
		time.Sleep(shortest)
		synctest.Wait()
		if got := f.readsOf(refusedRefChild); got != first+1 {
			t.Fatalf("retries of the refused ref within %v of its first refusal = %d, want 1", shortest, got-first)
		}
	})
}

// TestRelaySessionConnectionEndingUnderARefusedRefRetryResumesAtOnce pins that
// a connection that ends while recovery waits for the answer to a refused ref
// does not leave the others to the backoff of that ref.
func TestRelaySessionConnectionEndingUnderARefusedRefRetryResumesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRefusedRefFixture(t, refusedRefParent)
		f.setRefused(refusedRefChild, true)
		f.replaceConnection(t)
		parentReads, _, _, _ := f.settle()

		f.mu.Lock()
		f.hangUp = true
		f.mu.Unlock()
		for waited, ended := time.Duration(0), false; !ended; waited += refusedRefClientDelay {
			if waited > refusedRefRounds {
				t.Fatal("recovery did not retry the refused ref")
			}
			time.Sleep(refusedRefClientDelay)
			synctest.Wait()
			f.mu.Lock()
			ended = !f.hangUp
			f.mu.Unlock()
		}
		if later := f.readsOf(refusedRefParent); later == parentReads {
			t.Fatalf("parent reads = %d, want it resumed on a new connection at once", later)
		}
	})
}

// TestRelaySessionRecoveryAnnouncesARefBehindARacingRead pins that a ref whose
// recovery read waits behind another ref's read is still announced when that
// read is the one that reconnects.
func TestRelaySessionRecoveryAnnouncesARefBehindARacingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRefusedRefFixture(t, refusedRefParent)
		session := f.lease.(*relaySessionLease).session
		<-session.commandGate
		go func() {
			result, err := f.lease.Read(t.Context(), appwire.ThreadReadParams{Ref: refusedRefChild, Subscribe: true})
			if err != nil {
				t.Error(err)
				return
			}
			result.Handoff.Commit()
		}()
		synctest.Wait()
		f.replaceConnection(t)
		synctest.Wait()
		session.commandGate <- struct{}{}

		if _, _, parentResyncs, _ := f.settle(); parentResyncs != 1 {
			t.Fatalf("parent resyncs = %d, want 1", parentResyncs)
		}
	})
}

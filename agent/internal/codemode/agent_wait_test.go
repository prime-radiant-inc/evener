package codemode

import (
	"errors"
	"reflect"
	"sync"
	"testing"

	"primeradiant.com/evener/internal/testwait"
)

func TestAgentWaitCoalescesFollowersAndHandsOffResult(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		wait AgentWait
	)
	want := BridgeAgentResult{DelegateID: "dlg-1", Status: "completed", Text: "shared"}
	if res, ok, err := wait.Outcome(); ok || err != nil || !reflect.DeepEqual(res, BridgeAgentResult{}) {
		t.Fatalf("zero AgentWait Outcome = %v, ok=%t, err=%v; want no result and no error", res, ok, err)
	}
	mu.Lock()
	wait.Begin()
	done := wait.Active()
	mu.Unlock()
	if done == nil {
		t.Fatal("Begin did not install an active receiver")
	}

	type followerOutcome struct {
		res BridgeAgentResult
		ok  bool
		err error
	}
	followers := make([]chan followerOutcome, 2)
	joined := make(chan struct{}, len(followers))
	for i := range followers {
		followers[i] = make(chan followerOutcome, 1)
		go func(out chan<- followerOutcome) {
			mu.Lock()
			active := wait.Active()
			mu.Unlock()
			if active != done {
				out <- followerOutcome{err: errors.New("follower joined a different completion channel")}
				return
			}
			joined <- struct{}{}
			<-active
			mu.Lock()
			res, ok, err := wait.Outcome()
			mu.Unlock()
			out <- followerOutcome{res: res, ok: ok, err: err}
		}(followers[i])
	}
	for range followers {
		testwait.Receive(t, "follower to join the receiver", joined)
	}

	mu.Lock()
	wait.Complete(want)
	if res, ok, err := wait.Outcome(); !ok || err != nil || !reflect.DeepEqual(res, want) {
		t.Fatalf("Outcome after Complete = %v, %v, %v; want %v", res, ok, err, want)
	}
	if wait.Active() == nil {
		t.Fatal("Complete cleared the active receiver before Finish")
	}
	mu.Unlock()

	mu.Lock()
	wake := wait.Finish(nil)
	if wait.Active() != nil {
		t.Fatal("Finish left an active receiver installed")
	}
	mu.Unlock()
	select {
	case <-wake:
		t.Fatal("Finish closed the wake channel before the caller released its lock")
	default:
	}
	close(wake)

	for i, ch := range followers {
		out := testwait.Receive(t, "coalesced follower result", ch)
		if out.err != nil || !out.ok || !reflect.DeepEqual(out.res, want) {
			t.Fatalf("follower[%d] = %v, ok=%t, err=%v; want %v", i, out.res, out.ok, out.err, want)
		}
	}

	mu.Lock()
	res, ok, err := wait.Outcome()
	mu.Unlock()
	if !ok || err != nil || !reflect.DeepEqual(res, want) {
		t.Fatalf("completed Outcome = %v, %v, %v; want %v", res, ok, err, want)
	}
}

func TestAgentWaitHandsOffErrorIdentityAndClearsItOnBegin(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		wait AgentWait
	)
	sentinel := errors.New("receiver wait failed")

	mu.Lock()
	wait.Begin()
	done := wait.Active()
	mu.Unlock()

	follower := make(chan error, 1)
	go func() {
		<-done
		mu.Lock()
		res, ok, err := wait.Outcome()
		mu.Unlock()
		if ok || !reflect.DeepEqual(res, BridgeAgentResult{}) {
			follower <- errors.New("follower received a result on an error completion")
			return
		}
		follower <- err
	}()

	mu.Lock()
	wake := wait.Finish(sentinel)
	mu.Unlock()
	select {
	case <-wake:
		t.Fatal("Finish closed the wake channel before the caller released its lock")
	default:
	}
	close(wake)

	err := testwait.Receive(t, "follower error handoff", follower)
	if err != sentinel { //nolint:errorlint // Followers must receive the very same error, without wrapping.
		t.Fatalf("follower error = %v, want exact sentinel %v", err, sentinel)
	}

	mu.Lock()
	res, ok, outcomeErr := wait.Outcome()
	mu.Unlock()
	if ok || !reflect.DeepEqual(res, BridgeAgentResult{}) || outcomeErr != sentinel { //nolint:errorlint // The stored error must also retain its identity.
		t.Fatalf("error Outcome = %v, ok=%t, err=%v; want exact sentinel %v", res, ok, outcomeErr, sentinel)
	}

	mu.Lock()
	wait.Begin()
	nextDone := wait.Active()
	mu.Unlock()
	if nextDone == nil || nextDone == done {
		t.Fatal("Begin after an error did not install a fresh receiver channel")
	}
	mu.Lock()
	res, ok, outcomeErr = wait.Outcome()
	mu.Unlock()
	if ok || !reflect.DeepEqual(res, BridgeAgentResult{}) || outcomeErr != nil {
		t.Fatalf("Outcome after new Begin = %v, ok=%t, err=%v; want no result and cleared error", res, ok, outcomeErr)
	}
	mu.Lock()
	nextWake := wait.Finish(nil)
	mu.Unlock()
	close(nextWake)
}

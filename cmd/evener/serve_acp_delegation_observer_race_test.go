//go:build unix

package main

import (
	"context"
	"sync"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

// TestACPDelegateObserverSynchronizesUpdateAndFlush pins that concurrent
// session notifications arriving on the ACP reader goroutine do not race with
// the run goroutine detaching and flushing acpUpdates at settlement.
func TestACPDelegateObserverSynchronizesUpdateAndFlush(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		rows int
	)
	updates := newACPUpdates("turn-race", func(events.SessionEvent) {}, func(string, schema.Turn) error {
		mu.Lock()
		rows++
		mu.Unlock()
		return nil
	})
	capture := newACPTrailingText()
	breach := make(chan acpBreach, 1)
	observer := &acpDelegateObserver{}
	observer.begin(capture, updates, breach)

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			_ = observer.Update(context.Background(), acp.SessionNotification{
				Update: acp.UpdateAgentMessageText("chunk"),
			})
			if i == 10 {
				close(done)
			}
		}
	})
	<-done
	if err := updates.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	wg.Wait()
}

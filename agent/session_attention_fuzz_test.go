//go:build evenerfuzz

package agent

import (
	"context"
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

func FuzzDelegateWatchDelivery(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3})

	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 8 {
			program = program[:8]
		}
		fixture := newStableWatchRuntimeFixture(t, nil)
		for i := 0; i <= len(program); i++ {
			var value byte
			if i < len(program) {
				value = program[i]
			}
			onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{
				Message: fmt.Sprintf("stable-watch-%d-%02x", i, value),
			})
		}

		pending := fixture.requireOnePending(t)
		state := pending.state
		if state.SourceDelegateID != "dlg_source" || state.SourceDelegateGeneration != 1 {
			t.Fatalf("stable source identity = %q/%d, want dlg_source/1", state.SourceDelegateID, state.SourceDelegateGeneration)
		}
		if !state.StableReceiver || state.ReceiverSessionID != fixture.root.ID() || state.ReceiverDelegateID != "" {
			t.Fatalf("stable receiver identity = session:%q delegate:%q stable:%t", state.ReceiverSessionID, state.ReceiverDelegateID, state.StableReceiver)
		}

		attentionID := watch.StableAttentionID(state)
		result, err := fixture.source.drainJobManagerWatchSends(context.Background(), fixture.sourceJM, "")
		if err != nil {
			t.Fatalf("deliver stable watch: %v", err)
		}
		if !result.observerHandoff {
			t.Fatal("stable watch delivery did not report observer handoff")
		}
		if pending := fixture.sourceJM.pendingWatchSendDeliveries(); len(pending) != 0 {
			t.Fatalf("stable watch source remained pending: %#v", pending)
		}
		if got := countAttentionEntries(t, fixture.rootTranscriptPath, attentionID); got != 1 {
			t.Fatalf("stable watch attention count = %d, want 1", got)
		}

		if _, err := fixture.source.drainJobManagerWatchSends(context.Background(), fixture.sourceJM, ""); err != nil {
			t.Fatalf("repeat stable watch drain: %v", err)
		}
		if got := countAttentionEntries(t, fixture.rootTranscriptPath, attentionID); got != 1 {
			t.Fatalf("repeat drain duplicated stable watch attention: %d", got)
		}
	})
}

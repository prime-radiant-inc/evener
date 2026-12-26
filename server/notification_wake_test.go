package server

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent"
)

// A wake that arrives while the input channel's one slot is occupied is
// re-armed, not dropped: an idle session has no drain tail to notice the work.
// Repeated drops coalesce into one re-arm so one wake settles the queue.
func TestGuaranteedWakeDeliveredAndCoalesced(t *testing.T) {
	cases := []struct {
		name              string
		drops             int
		submit            func(*Server)
		verify            func(*testing.T, InputMessage)
		redeliveryFailure string
		coalesces         bool
	}{
		{
			name:   "notification delivered once the slot frees",
			drops:  1,
			submit: func(srv *Server) { srv.SubmitNotification() },
			verify: func(t *testing.T, msg InputMessage) {
				if msg.Kind != agent.EntryNotification {
					t.Fatalf("Kind = %v, want EntryNotification", msg.Kind)
				}
			},
			redeliveryFailure: "the dropped notification kick was never redelivered: an idle session is never told its job finished",
		},
		{
			name:   "queued input delivered once the slot frees",
			drops:  1,
			submit: func(srv *Server) { srv.SubmitPendingUserInput("session-under-full-slot") },
			verify: func(t *testing.T, msg InputMessage) {
				if !msg.QueuedInput {
					t.Fatalf("message = %#v, want QueuedInput", msg)
				}
				if msg.SessionID != "session-under-full-slot" {
					t.Fatalf("SessionID = %q, want session-under-full-slot", msg.SessionID)
				}
			},
			redeliveryFailure: "the dropped queued-input wake was never redelivered: a durably accepted message runs never, because nothing polls ProcessPendingUserInput",
		},
		{
			name:   "notification repeated drops wake once",
			drops:  5,
			submit: func(srv *Server) { srv.SubmitNotification() },
			verify: func(t *testing.T, msg InputMessage) {
				if msg.Kind != agent.EntryNotification {
					t.Fatalf("Kind = %v, want EntryNotification", msg.Kind)
				}
			},
			redeliveryFailure: "the dropped notification kicks were never redelivered",
			coalesces:         true,
		},
		{
			name:   "queued input repeated drops wake once",
			drops:  5,
			submit: func(srv *Server) { srv.SubmitPendingUserInput("session-under-full-slot") },
			verify: func(t *testing.T, msg InputMessage) {
				if !msg.QueuedInput {
					t.Fatalf("message = %#v, want QueuedInput", msg)
				}
			},
			redeliveryFailure: "the dropped queued-input wakes were never redelivered",
			coalesces:         true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			srv.SubmitContinuation("session-1", "keep the slot busy")
			for range tc.drops {
				tc.submit(srv)
			}

			if occupant := <-srv.InputCh(); occupant.Kind != agent.EntryGoalContinuation {
				t.Fatalf("first message Kind = %v, want EntryGoalContinuation (the occupant)", occupant.Kind)
			}
			select {
			case msg := <-srv.InputCh():
				tc.verify(t, msg)
			case <-time.After(10 * time.Second):
				t.Fatal(tc.redeliveryFailure)
			}
			if !tc.coalesces {
				return
			}
			// Negative assertion: nothing to poll for, so this waits a fixed
			// moment and asserts the absence of a second wake.
			time.Sleep(250 * time.Millisecond)
			select {
			case extra := <-srv.InputCh():
				t.Fatalf("a second wake arrived (%#v): repeated drops must coalesce into one re-arm", extra)
			default:
			}
		})
	}
}

// TestSubmitNotification_DeliveredOnceTheSlotFrees pins that a notification
// wake is guaranteed, not best-effort.
//
// The input channel holds one message. A notification kick that arrives while
// that slot is occupied used to be dropped outright: for a session that is
// mid-turn the drain loop's tail gate catches it, but an IDLE session has no
// tail to run, so the job that just finished waits for the next unrelated wake
// to be noticed at all. The kick is now re-armed and lands the moment the slot
// frees — no timer, no poll, just the send completing.
func TestSubmitNotification_DeliveredOnceTheSlotFrees(t *testing.T) {
	srv := NewServer(ServerConfig{})

	// Occupy the single slot with unrelated input.
	srv.SubmitContinuation("session-1", "keep the slot busy")
	srv.SubmitNotification()

	occupant := <-srv.InputCh()
	if occupant.Kind != agent.EntryGoalContinuation {
		t.Fatalf("first message Kind = %v, want EntryGoalContinuation (the occupant)", occupant.Kind)
	}

	select {
	case msg := <-srv.InputCh():
		if msg.Kind != agent.EntryNotification {
			t.Fatalf("Kind = %v, want EntryNotification", msg.Kind)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the dropped notification kick was never redelivered: an idle session is never told its job finished")
	}
}

// TestSubmitNotification_RepeatedDropsWakeOnce pins that the re-arm coalesces.
// The queue the wake drains is drained whole, so one wake settles any number of
// dropped kicks; re-arming per drop would push a burst of empty notification
// turns onto the session behind the real one.
func TestSubmitNotification_RepeatedDropsWakeOnce(t *testing.T) {
	srv := NewServer(ServerConfig{})

	srv.SubmitContinuation("session-1", "keep the slot busy")
	for range 5 {
		srv.SubmitNotification()
	}

	if occupant := <-srv.InputCh(); occupant.Kind != agent.EntryGoalContinuation {
		t.Fatalf("first message Kind = %v, want EntryGoalContinuation (the occupant)", occupant.Kind)
	}
	select {
	case msg := <-srv.InputCh():
		if msg.Kind != agent.EntryNotification {
			t.Fatalf("Kind = %v, want EntryNotification", msg.Kind)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the dropped notification kicks were never redelivered")
	}

	// Negative assertion: nothing to poll for, so this waits a fixed moment and
	// asserts the absence of a second wake.
	time.Sleep(250 * time.Millisecond)
	select {
	case extra := <-srv.InputCh():
		t.Fatalf("a second wake arrived (%v): repeated drops must coalesce into one re-arm", extra.Kind)
	default:
	}
}

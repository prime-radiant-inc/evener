package delegatestore

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestValidateTerminalPacket covers validateTerminalPacket
// for all branches: invalid kind, invalid message, invalid structured result,
// oversized structured result, invalid metadata, and valid packets.
func TestValidateTerminalPacket(t *testing.T) {
	t.Parallel()
	// Invalid kind.
	if err := validateTerminalPacket(TerminalPacket{Kind: "bad", Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("invalid kind should error")
	}
	// Missing message.
	if err := validateTerminalPacket(TerminalPacket{Kind: PacketReported}); err == nil {
		t.Fatal("missing message should error")
	}
	// Invalid message JSON.
	if err := validateTerminalPacket(TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`not json`)}); err == nil {
		t.Fatal("invalid message JSON should error")
	}
	// Invalid structured result JSON.
	if err := validateTerminalPacket(TerminalPacket{
		Kind:             PacketReported,
		Message:          json.RawMessage(`"ok"`),
		StructuredResult: json.RawMessage(`not json`),
	}); err == nil {
		t.Fatal("invalid structured result JSON should error")
	}
	// Oversized structured result.
	large := strings.Repeat("x", MaxTerminalStructuredResultBytes+1)
	if err := validateTerminalPacket(TerminalPacket{
		Kind:             PacketReported,
		Message:          json.RawMessage(`"ok"`),
		StructuredResult: json.RawMessage(`"` + large + `"`),
	}); err == nil {
		t.Fatal("oversized structured result should error")
	}
	// Invalid metadata JSON.
	if err := validateTerminalPacket(TerminalPacket{
		Kind:     PacketReported,
		Message:  json.RawMessage(`"ok"`),
		Metadata: json.RawMessage(`not json`),
	}); err == nil {
		t.Fatal("invalid metadata JSON should error")
	}
	// Valid reported packet.
	if err := validateTerminalPacket(TerminalPacket{
		Kind:    PacketReported,
		Message: json.RawMessage(`"result"`),
	}); err != nil {
		t.Fatalf("valid reported: %v", err)
	}
	// Valid terminal error packet.
	if err := validateTerminalPacket(TerminalPacket{
		Kind:    PacketTerminalError,
		Message: json.RawMessage(`"error message"`),
	}); err != nil {
		t.Fatalf("valid terminal error: %v", err)
	}
	// Valid with all optional fields.
	if err := validateTerminalPacket(TerminalPacket{
		Kind:             PacketReported,
		Message:          json.RawMessage(`"result"`),
		StructuredResult: json.RawMessage(`{"ok":true}`),
		Metadata:         json.RawMessage(`{"key":"value"}`),
	}); err != nil {
		t.Fatalf("valid with options: %v", err)
	}
}

// TestValidateFinishPacket covers validateFinishPacket
// for the error paths not covered by existing integration tests.
func TestValidateFinishPacket(t *testing.T) {
	t.Parallel()
	aggregate := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention}

	// completed_no_action with wrong trigger.
	aggNonAttention := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerInitial}
	if err := validateFinishPacket(aggNonAttention, &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}}, nil); err == nil {
		t.Fatal("completed_no_action with non-attention trigger should error")
	}
	// completed_no_action with wrong outcome.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeFailed}}, nil); err == nil {
		t.Fatal("completed_no_action with non-completed outcome should error")
	}
	// completed_no_action with delivery ID.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}, DeliveryID: "del_1"}, nil); err == nil {
		t.Fatal("completed_no_action with delivery ID should error")
	}
	// completed_no_action valid.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}}, nil); err != nil {
		t.Fatalf("valid completed_no_action: %v", err)
	}

	// Non-completed_no_action with nil packet -> error.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionReported}, nil); err == nil {
		t.Fatal("nil packet with reported disposition should error")
	}

	// Reported disposition with terminal-error packet kind -> error.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionReported, DeliveryID: "del"}, &TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"err"`)}); err == nil {
		t.Fatal("reported with terminal-error packet should error")
	}
	// Terminal-error disposition with reported packet kind -> error.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionTerminalError, DeliveryID: "del"}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("terminal-error with reported packet should error")
	}

	// Empty delivery ID (non-observer-callback) -> error.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionReported, DeliveryID: ""}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("empty delivery ID should error")
	}

	// Valid reported with delivery ID.
	if err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionReported, DeliveryID: "del_1"}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("valid reported: %v", err)
	}
}

// TestValidateFinishPacketObserverCallback covers the observer-callback path.
func TestValidateFinishPacketObserverCallback(t *testing.T) {
	t.Parallel()
	aggregate := &Aggregate{
		DelegateID:       "dlg_1",
		Trigger:          TriggerAttention,
		PreparedTerminal: &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)},
	}
	// Valid observer callback — pass a non-nil packet (the function parameter)
	// even though finish.Packet is nil.
	if err := validateFinishPacket(aggregate, &RunFinished{
		Disposition:               DispositionReported,
		ObserverCallbackDelivered: true,
	}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("valid observer callback: %v", err)
	}
	// Observer callback with wrong trigger.
	aggBad := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerInitial, PreparedTerminal: &TerminalPacket{}}
	if err := validateFinishPacket(aggBad, &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("observer callback with wrong trigger should error")
	}
	// Observer callback without prepared terminal.
	aggNoPrep := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention}
	if err := validateFinishPacket(aggNoPrep, &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("observer callback without prepared terminal should error")
	}
	// Observer callback with delivery ID.
	if err := validateFinishPacket(aggregate, &RunFinished{
		Disposition:               DispositionReported,
		ObserverCallbackDelivered: true,
		DeliveryID:                "del_1",
	}, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("observer callback with delivery ID should error")
	}
}

// TestAppendDelivery covers appendDelivery for the error
// paths: empty delivery ID, nil packet, wrong delivery ID format, duplicate.
func TestAppendDelivery(t *testing.T) {
	t.Parallel()
	aggregate := &Aggregate{DelegateID: "dlg_1", Generation: 1}

	// Empty delivery ID -> error.
	if err := appendDelivery(aggregate, "", 1, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("empty delivery ID should error")
	}
	// Nil packet -> error.
	if err := appendDelivery(aggregate, "del_1", 1, nil); err == nil {
		t.Fatal("nil packet should error")
	}
	// Wrong delivery ID format.
	if err := appendDelivery(aggregate, "wrong_id", 1, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("wrong delivery ID format should error")
	}
	// Valid delivery.
	wantID := "dlg_1/delivery/1"
	if err := appendDelivery(aggregate, wantID, 1, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("valid delivery: %v", err)
	}
	if len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].DeliveryID != wantID {
		t.Fatalf("pending deliveries = %+v", aggregate.PendingDeliveries)
	}
	// Duplicate delivery -> error.
	if err := appendDelivery(aggregate, wantID, 1, &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}); err == nil {
		t.Fatal("duplicate delivery should error")
	}
}

// TestTerminalPacketValidation covers validateTerminalPacket's field checks:
// each invalid field is rejected and every valid packet shape is accepted.
func TestTerminalPacketValidation(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", MaxTerminalStructuredResultBytes+1)
	tests := []struct {
		name   string
		packet TerminalPacket
		valid  bool
	}{
		{name: "invalid kind", packet: TerminalPacket{Kind: "bad", Message: json.RawMessage(`"ok"`)}},
		{name: "missing message", packet: TerminalPacket{Kind: PacketReported}},
		{name: "invalid message JSON", packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`not json`)}},
		{name: "invalid structured result JSON", packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`), StructuredResult: json.RawMessage(`not json`)}},
		{name: "oversized structured result", packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`), StructuredResult: json.RawMessage(`"` + large + `"`)}},
		{name: "invalid metadata JSON", packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`), Metadata: json.RawMessage(`not json`)}},
		{name: "valid reported packet", packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"result"`)}, valid: true},
		{name: "valid terminal error packet", packet: TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"error message"`)}, valid: true},
		{name: "valid optional fields", packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"result"`), StructuredResult: json.RawMessage(`{"ok":true}`), Metadata: json.RawMessage(`{"key":"value"}`)}, valid: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTerminalPacket(tc.packet)
			if tc.valid {
				if err != nil {
					t.Fatalf("validateTerminalPacket: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validateTerminalPacket accepted an invalid packet")
			}
		})
	}
}

// TestFinishPacketValidation covers validateFinishPacket's disposition, packet
// and observer-callback rules, each row naming the finish it judges.
func TestFinishPacketValidation(t *testing.T) {
	t.Parallel()
	agg := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention}
	prepared := &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention, PreparedTerminal: &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}}
	reported := &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}
	terminalError := &TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"err"`)}
	tests := []struct {
		name string
		agg  *Aggregate
		fin  *RunFinished
		pkt  *TerminalPacket
		ok   bool
		want string
	}{
		{name: "completed_no_action with non-attention trigger", agg: &Aggregate{DelegateID: "dlg_1", Trigger: TriggerInitial}, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}}},
		{name: "completed_no_action with non-completed outcome", agg: agg, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeFailed}}},
		{name: "completed_no_action with delivery ID", agg: agg, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}, DeliveryID: "del_1"}},
		{name: "completed_no_action valid", agg: agg, fin: &RunFinished{Disposition: DispositionCompletedNoAction, Outcome: Outcome{Status: OutcomeCompleted}}, ok: true},
		{name: "reported with nil packet", agg: agg, fin: &RunFinished{Disposition: DispositionReported}},
		{name: "reported with terminal-error packet", agg: agg, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "del"}, pkt: terminalError},
		{name: "terminal-error with reported packet", agg: agg, fin: &RunFinished{Disposition: DispositionTerminalError, DeliveryID: "del"}, pkt: reported},
		{name: "reported with empty delivery ID", agg: agg, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: ""}, pkt: reported},
		{name: "reported valid", agg: agg, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "del_1"}, pkt: reported, ok: true},
		{name: "bad packet nil", agg: &Aggregate{DelegateID: "dlg_a", Trigger: TriggerInitial}, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "x"}, want: "no terminal packet"},
		{name: "bad packet invalid kind", agg: &Aggregate{DelegateID: "dlg_a", Trigger: TriggerInitial}, fin: &RunFinished{Disposition: DispositionReported, DeliveryID: "x"}, pkt: &TerminalPacket{Kind: "bad", Message: json.RawMessage(`"x"`)}, want: "finish packet"},
		{name: "observer callback valid", agg: prepared, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, pkt: reported, ok: true},
		{name: "observer callback wrong trigger", agg: &Aggregate{DelegateID: "dlg_1", Trigger: TriggerInitial, PreparedTerminal: &TerminalPacket{}}, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, pkt: reported},
		{name: "observer callback without prepared terminal", agg: &Aggregate{DelegateID: "dlg_1", Trigger: TriggerAttention}, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true}, pkt: reported},
		{name: "observer callback with delivery ID", agg: prepared, fin: &RunFinished{Disposition: DispositionReported, ObserverCallbackDelivered: true, DeliveryID: "del_1"}, pkt: reported},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateFinishPacket(tc.agg, tc.fin, tc.pkt)
			if tc.ok {
				if err != nil {
					t.Fatalf("validateFinishPacket: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validateFinishPacket accepted an invalid finish")
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateFinishPacket error = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestAppendDeliveryValidation covers appendDelivery's input checks and FIFO
// queueing: each invalid delivery is refused and a valid one queues once.
func TestAppendDeliveryValidation(t *testing.T) {
	t.Parallel()
	reported := &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}
	wantID := "dlg_1/delivery/1"
	tests := []struct {
		name       string
		deliveryID string
		packet     *TerminalPacket
		pendingID  string
		ok         bool
	}{
		{name: "empty delivery ID", deliveryID: "", packet: reported},
		{name: "nil packet", deliveryID: "del_1"},
		{name: "wrong delivery ID format", deliveryID: "wrong_id", packet: reported},
		{name: "valid delivery", deliveryID: wantID, packet: reported, ok: true},
		{name: "duplicate delivery", deliveryID: wantID, packet: reported, pendingID: wantID},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			aggregate := &Aggregate{DelegateID: "dlg_1", Generation: 1}
			if tc.pendingID != "" {
				aggregate.PendingDeliveries = append(aggregate.PendingDeliveries, PendingDelivery{DeliveryID: tc.pendingID})
			}
			err := appendDelivery(aggregate, tc.deliveryID, 1, tc.packet)
			if tc.ok {
				if err != nil {
					t.Fatalf("appendDelivery: %v", err)
				}
				if len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].DeliveryID != wantID {
					t.Fatalf("pending deliveries = %+v", aggregate.PendingDeliveries)
				}
				return
			}
			if err == nil {
				t.Fatal("appendDelivery accepted an invalid delivery")
			}
		})
	}
}

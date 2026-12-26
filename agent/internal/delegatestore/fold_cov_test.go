package delegatestore

import (
	"encoding/json"
	"strings"
	"testing"
)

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

// TestAppendDeliveryValidation covers appendDelivery's input checks and
// queueing: each invalid delivery is refused, a valid delivery queues once,
// and appending it again is refused.
func TestAppendDeliveryValidation(t *testing.T) {
	t.Parallel()
	reported := &TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"ok"`)}
	wantID := "dlg_1/delivery/1"
	tests := []struct {
		name               string
		deliveryID         string
		packet             *TerminalPacket
		validThenDuplicate bool
	}{
		{name: "empty delivery ID", deliveryID: "", packet: reported},
		{name: "nil packet", deliveryID: "del_1"},
		{name: "wrong delivery ID format", deliveryID: "wrong_id", packet: reported},
		{name: "valid delivery queues and its duplicate is rejected", deliveryID: wantID, packet: reported, validThenDuplicate: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			aggregate := &Aggregate{DelegateID: "dlg_1", Generation: 1}
			err := appendDelivery(aggregate, tc.deliveryID, 1, tc.packet)
			if !tc.validThenDuplicate {
				if err == nil {
					t.Fatal("appendDelivery accepted an invalid delivery")
				}
				return
			}
			if err != nil {
				t.Fatalf("appendDelivery: %v", err)
			}
			if len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].DeliveryID != wantID {
				t.Fatalf("pending deliveries = %+v", aggregate.PendingDeliveries)
			}
			if err := appendDelivery(aggregate, tc.deliveryID, 1, tc.packet); err == nil {
				t.Fatal("appendDelivery accepted a duplicate delivery")
			}
		})
	}
}

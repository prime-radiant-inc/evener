//go:build evenerfuzz

package delegatestore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func FuzzFold(f *testing.F) {
	f.Add([]byte{0, 1, 2, 0, 1, 2, 7})
	f.Add([]byte{9, 3, 4, 5, 6})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 64 {
			program = program[:64]
		}
		events := buildFoldProgram(program)
		first, firstErr := Fold(events)
		second, secondErr := Fold(events)
		if fmt.Sprint(firstErr) != fmt.Sprint(secondErr) {
			t.Fatalf("Fold errors differ: first=%v second=%v", firstErr, secondErr)
		}
		if !bytes.Equal(mustMarshalFuzz(t, first), mustMarshalFuzz(t, second)) {
			t.Fatalf("Fold is nondeterministic:\nfirst=%s\nsecond=%s", mustMarshalFuzz(t, first), mustMarshalFuzz(t, second))
		}

		gap := cloneEvents(events)
		gap[len(gap)-1].Seq++
		if _, err := Fold(gap); err == nil {
			t.Fatal("Fold accepted a sequence gap")
		}
		mismatch := cloneEvent(events[0])
		mismatch.RunStarted = &RunStarted{Generation: 1, Trigger: TriggerInitial, StartedAt: time.Unix(1, 0).UTC()}
		if err := Apply(make(State), mismatch); err == nil {
			t.Fatal("Apply accepted a mismatched event payload")
		}
	})
}

func FuzzStoreReplay(f *testing.F) {
	f.Add([]byte("reported result"), false)
	f.Add([]byte("terminal failure"), true)
	f.Add([]byte{}, false)

	f.Fuzz(func(t *testing.T, message []byte, terminalError bool) {
		if len(message) > 256 {
			message = message[:256]
		}
		messageJSON, err := json.Marshal(string(message))
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		packet := TerminalPacket{Kind: PacketReported, Message: messageJSON, StructuredResult: json.RawMessage(`{"ok":true}`)}
		outcome := Outcome{Status: OutcomeCompleted, EndedAt: time.Unix(20, 0).UTC()}
		disposition := DispositionReported
		if terminalError {
			packet.Kind = PacketTerminalError
			packet.StructuredResult = nil
			outcome.Status = OutcomeFailed
			disposition = DispositionTerminalError
			if len(message) > 0 && message[0]&1 == 1 {
				resumable := true
				outcome.Status = OutcomeExhausted
				outcome.Reason = "tool_round_budget_exhausted"
				outcome.ExhaustionBudget = ExhaustionBudgetToolRounds
				outcome.ExhaustionLimit = int(message[0]) + 1
				outcome.Resumable = &resumable
				packet.Metadata = json.RawMessage(fmt.Sprintf(`{"exhaustion_budget":"%s","exhaustion_limit":%d,"resumable":true}`, outcome.ExhaustionBudget, outcome.ExhaustionLimit))
			}
		}

		path := filepath.Join(t.TempDir(), "delegates.jsonl")
		store, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		_, state, err := store.AppendBatch(make(State), []Event{
			fuzzCreatedEvent("dlg_fuzz"),
			{
				Kind:       EventDelegateRunStarted,
				DelegateID: "dlg_fuzz",
				RunStarted: &RunStarted{Generation: 1, Trigger: TriggerInitial, StartedAt: time.Unix(10, 0).UTC()},
			},
		})
		if err != nil {
			_ = store.Close()
			t.Fatalf("Append create/start: %v", err)
		}
		_, accepted, err := store.AppendBatch(state, []Event{
			{
				Kind:             EventDelegateTerminalPrepared,
				DelegateID:       "dlg_fuzz",
				TerminalPrepared: &TerminalPrepared{Generation: 1, Packet: packet},
			},
			{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_fuzz",
				RunFinished: &RunFinished{
					Generation:  1,
					Outcome:     outcome,
					Disposition: disposition,
					DeliveryID:  "dlg_fuzz/delivery/1",
				},
			},
		})
		if err != nil {
			_ = store.Close()
			t.Fatalf("Append prepare/finish: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		events, err := reopened.Load()
		if err != nil {
			_ = reopened.Close()
			t.Fatalf("Load: %v", err)
		}
		replayed, err := Fold(events)
		if err != nil {
			_ = reopened.Close()
			t.Fatalf("Fold reloaded: %v", err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("close reopened: %v", err)
		}
		if !bytes.Equal(mustMarshalFuzz(t, replayed), mustMarshalFuzz(t, accepted)) {
			t.Fatalf("reopen state differs:\nreplayed=%s\naccepted=%s", mustMarshalFuzz(t, replayed), mustMarshalFuzz(t, accepted))
		}
	})
}

func FuzzReadEvents(f *testing.F) {
	f.Add([]byte("{\"version\":1}\n"))
	f.Add([]byte("{\"version\":99}\n"))
	f.Add([]byte("{\"version\":1}\n{\"events\":["))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 4096 {
			raw = raw[:4096]
		}
		path := filepath.Join(t.TempDir(), "delegates.jsonl")
		if err := os.WriteFile(path, raw, 0o400); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		fixed := time.Unix(1_000_000, 0).UTC()
		if err := os.Chtimes(path, fixed, fixed); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		beforeBytes, beforeInfo := readFuzzSnapshot(t, path)

		first, firstErr := ReadEvents(path)
		second, secondErr := ReadEvents(path)
		if fmt.Sprint(firstErr) != fmt.Sprint(secondErr) {
			t.Fatalf("ReadEvents errors differ: first=%v second=%v", firstErr, secondErr)
		}
		if !bytes.Equal(mustMarshalFuzz(t, first), mustMarshalFuzz(t, second)) {
			t.Fatalf("ReadEvents results differ: first=%s second=%s", mustMarshalFuzz(t, first), mustMarshalFuzz(t, second))
		}
		afterBytes, afterInfo := readFuzzSnapshot(t, path)
		if !bytes.Equal(afterBytes, beforeBytes) {
			t.Fatalf("ReadEvents changed bytes:\nafter=%q\nbefore=%q", afterBytes, beforeBytes)
		}
		if afterInfo.Mode() != beforeInfo.Mode() || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
			t.Fatalf("ReadEvents changed metadata: after=%v/%v before=%v/%v", afterInfo.Mode(), afterInfo.ModTime(), beforeInfo.Mode(), beforeInfo.ModTime())
		}
	})
}

func buildFoldProgram(program []byte) []Event {
	events := []Event{fuzzCreatedEvent("dlg_fuzz")}
	state, err := Fold(sequenceFuzzEvents(events))
	if err != nil {
		panic(err)
	}
	for _, operation := range program {
		aggregate := state["dlg_fuzz"]
		var candidate Event
		switch operation % 8 {
		case 0:
			candidate = Event{
				Kind:       EventDelegateRunStarted,
				DelegateID: "dlg_fuzz",
				RunStarted: &RunStarted{Generation: aggregate.Generation + 1, Trigger: TriggerOwnerInput, StartedAt: time.Unix(int64(len(events)+1), 0).UTC()},
			}
		case 1:
			candidate = Event{
				Kind:             EventDelegateTerminalPrepared,
				DelegateID:       "dlg_fuzz",
				TerminalPrepared: &TerminalPrepared{Generation: aggregate.Generation, Packet: TerminalPacket{Kind: PacketReported, Message: json.RawMessage(`"done"`)}},
			}
		case 2:
			candidate = Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_fuzz",
				RunFinished: &RunFinished{
					Generation:  aggregate.Generation,
					Outcome:     Outcome{Status: OutcomeCompleted, EndedAt: time.Unix(int64(len(events)+1), 0).UTC()},
					Disposition: DispositionReported,
					DeliveryID:  fmt.Sprintf("dlg_fuzz/delivery/%d", aggregate.Generation),
				},
			}
		case 3:
			candidate = Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_fuzz", ResumabilityClosed: &ResumabilityClosed{Reason: "fuzz_closed"}}
		case 4:
			candidate = Event{Kind: EventDelegateSubtreeStopRequested, DelegateID: "dlg_fuzz", SubtreeStopRequested: &SubtreeStopRequested{TargetDelegateID: "dlg_fuzz"}}
		case 5:
			candidate = Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_fuzz",
				RunFinished: &RunFinished{
					Generation:  aggregate.Generation,
					Outcome:     Outcome{Status: OutcomeStopped, EndedAt: time.Unix(int64(len(events)+1), 0).UTC()},
					Disposition: DispositionTerminalError,
					DeliveryID:  fmt.Sprintf("dlg_fuzz/delivery/%d", aggregate.Generation),
					Packet:      &TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"stopped"`)},
				},
			}
		case 6:
			candidate = Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_fuzz", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: aggregate.PendingStopSeq}}
		case 7:
			deliveryID := ""
			if len(aggregate.PendingDeliveries) > 0 {
				deliveryID = aggregate.PendingDeliveries[0].DeliveryID
			}
			candidate = Event{Kind: EventDelegateDeliveryAcknowledged, DelegateID: "dlg_fuzz", DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: deliveryID}}
		}
		candidate.Seq = uint64(len(events) + 1)
		next, cloneErr := shareState(state)
		if cloneErr != nil {
			panic(cloneErr)
		}
		if Apply(next, candidate) != nil {
			continue
		}
		state = next
		events = append(events, candidate)
	}
	return sequenceFuzzEvents(events)
}

func fuzzCreatedEvent(id string) Event {
	return Event{
		Kind:       EventDelegateCreated,
		DelegateID: id,
		Created: &DelegateCreated{Descriptor: Descriptor{
			ChildSessionID:  "session_" + id,
			TranscriptRef:   "transcript:" + id,
			OwnerSessionID:  "root",
			Task:            "fuzz task",
			AgentType:       "worker",
			ToolNameCeiling: []string{"communicate"},
			Resumable:       true,
		}},
	}
}

func sequenceFuzzEvents(events []Event) []Event {
	events = cloneEvents(events)
	for i := range events {
		events[i].Seq = uint64(i + 1)
	}
	return events
}

func mustMarshalFuzz(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	return encoded
}

func readFuzzSnapshot(t *testing.T, path string) ([]byte, os.FileInfo) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	return raw, info
}

// envelopePayload pairs a kind with a function that attaches its payload. The
// pairs are derived from Event's own payload fields (JSON name x belongs to
// "delegate_x"), not from eventKindSpecs, so this target stays an independent
// oracle: a table row bound to the wrong payload, or a row missing for a
// payload field, disagrees with the expectation below.
//
// A kind with no payload field is invisible to this enumeration;
// TestEventKindTableComplete owns that case. Order is Event field declaration
// order, which fixes what the f.Add seed indices below mean.
type envelopePayload struct {
	kind   EventKind
	attach func(*Event)
}

func envelopePayloads(tb testing.TB) []envelopePayload {
	tb.Helper()
	fields := eventPayloadFields(tb)
	payloads := make([]envelopePayload, 0, len(fields))
	for _, field := range fields {
		payloads = append(payloads, envelopePayload{
			kind: eventKindForField(field),
			attach: func(event *Event) {
				attachEventPayloadField(event, field)
			},
		})
	}
	return payloads
}

// FuzzDelegateEventEnvelope drives the envelope rule over the cross product of
// every event kind against every combination of attached payloads.
//
// The delegate log is replayed to rebuild state after a restart, so an event
// whose payload does not match its kind is a corruption that folds into state
// as something that never happened — a run recorded as started because a
// RunStarted payload rode along on a differently-kinded event, say. The rule is
// deliberately strict: exactly one payload, and it must be the kind's own.
//
// Enumerating the cross product is the point. Every kind against every payload
// combination is far more than a table of hand-written cases covers, and the
// pairs are derived from Event's fields rather than from the table the
// validator walks, so a row whose payload binding is wrong or missing fails the
// derived expectation.
func FuzzDelegateEventEnvelope(f *testing.F) {
	payloads := envelopePayloads(f)
	f.Add(0, uint16(1), "dlg_1")      // created, matching payload
	f.Add(0, uint16(0), "dlg_1")      // created, no payload
	f.Add(0, uint16(3), "dlg_1")      // created, two payloads
	f.Add(1, uint16(1), "dlg_1")      // run started, created's payload
	f.Add(0, uint16(1), "")           // matching payload, no delegate id
	f.Add(99, uint16(1), "dlg_1")     // unknown kind
	f.Add(3, uint16(65535), "dlg_1")  // every payload at once (16/16 mask bits)
	f.Add(8, uint16(256), "dlg_1")    // attention changed, matching payload
	f.Add(9, uint16(512), "dlg_1")    // update posted, matching payload
	f.Add(10, uint16(1024), "dlg_1")  // intent stated, matching payload
	f.Add(15, uint16(32768), "dlg_1") // admission recorded, matching payload

	f.Fuzz(func(t *testing.T, kindIndex int, payloadMask uint16, delegateID string) {
		if len(delegateID) > 256 {
			t.Skip()
		}

		event := Event{DelegateID: delegateID, Seq: 1}
		knownKind := kindIndex >= 0 && kindIndex < len(payloads)
		if knownKind {
			event.Kind = payloads[kindIndex].kind
		} else {
			event.Kind = EventKind("not-a-kind")
		}

		attached := 0
		matching := false
		for i, entry := range payloads {
			if payloadMask&(1<<uint(i)) == 0 {
				continue
			}
			entry.attach(&event)
			attached++
			if knownKind && i == kindIndex {
				matching = true
			}
		}

		wantAccept := delegateID != "" && knownKind && attached == 1 && matching
		err := validateEventEnvelope(event)
		if wantAccept != (err == nil) {
			t.Fatalf("validateEventEnvelope(kind=%q id=%q payloads=%d matching=%v) = %v, want accept=%v",
				event.Kind, delegateID, attached, matching, err, wantAccept)
		}

		// Whatever the envelope refuses must never reach state. Fold is the
		// door the replay path actually goes through, so the guarantee has to
		// hold there and not only in the validator.
		if err != nil {
			if _, foldErr := Fold([]Event{event}); foldErr == nil {
				t.Fatalf("Fold accepted an event the envelope rejected: kind=%q payloads=%d", event.Kind, attached)
			}
		}
	})
}

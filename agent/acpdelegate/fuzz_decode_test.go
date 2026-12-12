package acpdelegate

import (
	"encoding/json"
	"errors"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// FuzzDecodePacketAndAdmissionReceipt exercises every JSON decode boundary in
// acpdelegate: terminal packet text/metadata decoding and recorded admission
// receipt replay.
func FuzzDecodePacketAndAdmissionReceipt(f *testing.F) {
	f.Add([]byte(`"settled report"`), []byte(`{"truncated":true}`), []byte(`{"child_id":"dlg_1","run_id":"dlg_1:1"}`))
	f.Add([]byte(`plain text`), []byte(`{"truncated":false}`), []byte(`{"status":"closed"}`))
	f.Add([]byte(``), []byte(``), []byte(``))
	f.Add([]byte(`null`), []byte(`{"truncated":"yes"}`), []byte(`{`))
	f.Add([]byte(`123`), []byte(`[]`), []byte(`null`))

	f.Fuzz(func(t *testing.T, msgRaw, metaRaw, receiptRaw []byte) {
		pkt := &delegatestore.TerminalPacket{
			Message:  json.RawMessage(msgRaw),
			Metadata: json.RawMessage(metaRaw),
		}
		_ = packetText(pkt)
		_ = packetTruncated(pkt)

		// Any valid UTF-8 string marshaled as JSON must round-trip verbatim through packetText.
		if utf8.Valid(msgRaw) {
			if encoded, err := json.Marshal(string(msgRaw)); err == nil {
				got := packetText(&delegatestore.TerminalPacket{Message: encoded})
				if got != string(msgRaw) {
					t.Fatalf("packetText(json.Marshal(%q)) = %q, want verbatim round-trip", string(msgRaw), got)
				}
			}
		}

		// Explicit boolean metadata must decode accurately.
		if !packetTruncated(&delegatestore.TerminalPacket{Metadata: json.RawMessage(`{"truncated":true}`)}) {
			t.Fatal("packetTruncated failed on truncated:true")
		}
		if packetTruncated(&delegatestore.TerminalPacket{Metadata: json.RawMessage(`{"truncated":false}`)}) {
			t.Fatal("packetTruncated returned true on truncated:false")
		}

		// Replay admission boundary: matching digest decodes receipt or errors cleanly;
		// mismatched digest must always return RefusalConflict without decoding.
		c := &Controller{
			admissions: map[admissionKey]delegatestore.AdmissionRecorded{
				{operation: operationDelegateStart, key: "req-1"}: {
					Operation: operationDelegateStart,
					Key:       "req-1",
					Digest:    "digest-a",
					Receipt:   json.RawMessage(receiptRaw),
				},
				{operation: operationDelegateStop, key: "req-2"}: {
					Operation: operationDelegateStop,
					Key:       "req-2",
					Digest:    "digest-a",
					Receipt:   json.RawMessage(receiptRaw),
				},
			},
		}
		_, replayed, err := replayAdmissionLocked[Receipt](c, operationDelegateStart, "req-1", "digest-a")
		if err == nil && !replayed {
			t.Fatal("expected replayed=true on matching digest with valid Receipt")
		}
		_, stopReplayed, stopErr := replayAdmissionLocked[RunStop](c, operationDelegateStop, "req-2", "digest-a")
		if stopErr == nil && !stopReplayed {
			t.Fatal("expected replayed=true on matching digest with valid RunStop")
		}
		_, conflictReplayed, conflictErr := replayAdmissionLocked[Receipt](c, operationDelegateStart, "req-1", "digest-b")
		if conflictReplayed {
			t.Fatal("expected replayed=false on mismatched digest")
		}
		var refusal *RefusalError
		if !errors.As(conflictErr, &refusal) || refusal.Code != RefusalConflict {
			t.Fatalf("mismatched digest err = %v, want RefusalConflict", conflictErr)
		}
	})
}

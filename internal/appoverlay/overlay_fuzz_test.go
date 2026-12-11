package appoverlay

import (
	"bytes"
	"encoding/json"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
)

// FuzzWithLatestCodeCallPhase pins the live phase merge in both directions:
// a raw state that is not a JSON object is handed back unchanged, so a phase
// event can never destroy tool state this build cannot read, and any raw state
// the merge does rewrite decodes back into the code_call envelope with exactly
// one latest phase record. Invalid UTF-8 in the phase is replaced by
// json.Marshal's own escape, so the phase text is compared only for valid
// input.
func FuzzWithLatestCodeCallPhase(f *testing.F) {
	f.Add([]byte(`{"ok":true,"code_call":{"outer_call_id":"c1","phases":[{"phase":"old"}]}}`), "scan")
	f.Add([]byte(`{not json`), "scan")
	f.Add([]byte(`[1,2,3]`), "scan")
	f.Add([]byte(`null`), "scan")
	f.Add([]byte(nil), "scan")
	f.Add([]byte(``), "plan")
	f.Add([]byte(`{}`), "编写 ✓")
	f.Add([]byte(`{"code_call":5}`), "draft")

	f.Fuzz(func(t *testing.T, raw []byte, phase string) {
		merged := withLatestCodeCallPhase(json.RawMessage(raw), phase)
		if len(raw) == 0 {
			assertLatestCodeCallPhase(t, merged, phase)
			return
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil || object == nil {
			if !bytes.Equal(merged, raw) {
				t.Fatalf("non-object raw %q replaced by %q", raw, merged)
			}
			return
		}
		if codeCall, ok := object["code_call"]; ok {
			var inner map[string]json.RawMessage
			if err := json.Unmarshal(codeCall, &inner); err != nil || inner == nil {
				if !bytes.Equal(merged, raw) {
					t.Fatalf("malformed code_call in %q replaced by %q", raw, merged)
				}
				return
			}
		}
		assertLatestCodeCallPhase(t, merged, phase)
	})
}

// assertLatestCodeCallPhase requires the rewritten raw to be valid JSON whose
// code_call holds exactly one phase record. The phase text is compared only
// when it is valid UTF-8; json.Marshal replaces invalid bytes, which is the
// best effort the merge promises.
func assertLatestCodeCallPhase(t *testing.T, merged json.RawMessage, phase string) {
	t.Helper()
	var envelope struct {
		CodeCall schema.CodeCallEvidence `json:"code_call"`
	}
	if err := json.Unmarshal(merged, &envelope); err != nil {
		t.Fatalf("merged raw %q is not valid JSON: %v", merged, err)
	}
	if len(envelope.CodeCall.Phases) != 1 {
		t.Fatalf("merged raw %q: phases = %+v, want exactly one", merged, envelope.CodeCall.Phases)
	}
	if got := envelope.CodeCall.Phases[0].Phase; utf8.ValidString(phase) && got != phase {
		t.Fatalf("merged raw %q: phase = %q, want %q", merged, got, phase)
	}
}

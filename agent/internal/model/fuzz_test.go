//go:build evenerfuzz

package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func FuzzResponsesContinuationEligibility(f *testing.F) {
	f.Add([]byte{0})
	f.Add([]byte{1, 1, 0, 0})
	f.Add([]byte{1, 1, 2, 1, 1})
	f.Add([]byte{1, 0, 4, 2, 3, 5})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			data = data[:64]
		}
		next := func(i int) byte {
			if len(data) == 0 {
				return 0
			}
			return data[i%len(data)]
		}

		history := make([]schema.Turn, 0, 10)
		if next(0)&1 != 0 {
			history = append(history, schema.Turn{Kind: schema.TurnCheckpoint})
		}
		anchor := schema.Turn{
			Kind:                            schema.TurnAssistant,
			Message:                         llm.Assistant("anchor"),
			Timestamp:                       time.Unix(int64(next(1)), 0).UTC(),
			ResponseID:                      "resp",
			ResponseIDHash:                  "hash",
			ResponseEndpoint:                "endpoint",
			ResponseStorageScopeFingerprint: "scope",
			ResponseRequestFingerprint:      "request",
			ResponseContextMarker:           responseContextMarkerV2,
		}
		callID := strings.TrimSpace(string(data))
		if callID == "" {
			callID = "call"
		}
		anchor.Message.Content = append(anchor.Message.Content, llm.ContentPart{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: callID, Name: "tool"},
		})
		if next(2)&1 != 0 {
			anchor.ResponseIDHash = ""
		}
		history = append(history, anchor)

		for i := 3; i < len(data) && len(history) < 10; i++ {
			switch next(i) % 6 {
			case 0:
				history = append(history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(string(data[:i]))})
			case 1:
				history = append(history, schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed(callID, "tool", "ok", false)})
			case 2:
				history = append(history, schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("orphan", "tool", "bad", true)})
			case 3:
				history = append(history, schema.Turn{Kind: schema.TurnSteering, Message: llm.User("steer")})
			case 4:
				history = append(history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentImage}}}})
			case 5:
				history = append(history, schema.Turn{Kind: schema.TurnSummary})
			}
		}

		systemPromptAsUser := next(3)&4 != 0
		candidate, decision := SelectContinuationAnchor(systemPromptAsUser, history)
		candidate2, decision2 := SelectContinuationAnchor(systemPromptAsUser, append([]schema.Turn(nil), history...))
		if decision != decision2 || candidate.TurnIndex != candidate2.TurnIndex || len(candidate.Delta) != len(candidate2.Delta) {
			t.Fatalf("continuation selection is not deterministic: (%+v,%+v) vs (%+v,%+v)", candidate, decision, candidate2, decision2)
		}
		if decision.HistoryMode == llm.HistoryModeResponsesDelta {
			if decision.Reason != "continuation_anchor_candidate" || candidate.TurnIndex < 0 || candidate.TurnIndex >= len(history) || len(candidate.Delta) == 0 {
				t.Fatalf("invalid delta decision: candidate=%+v decision=%+v history=%d", candidate, decision, len(history))
			}
		}

		reservation := ReserveContinuationHistory(history)
		if !reservation.StillCurrent(history) {
			t.Fatal("fresh history reservation must still be current")
		}
		changed := append([]schema.Turn(nil), history...)
		changed = append(changed, schema.Turn{Kind: schema.TurnUserInput})
		if reservation.StillCurrent(changed) {
			t.Fatal("reservation must reject a changed history length")
		}
	})
}

// FuzzAcPartialJSONStringField asserts three properties:
//
//   - never-panic + determinism: the extractor and the escape decoder run twice
//     on arbitrary bytes and must agree with themselves.
//   - well-formed round-trip: for a genuinely valid single-field object
//     {"<field>":<value>} produced by encoding/json, the lenient extractor must
//     recover exactly the value encoding/json put in. This pins the extractor's
//     escape handling (`\n`, `\"`, `\uXXXX`, HTML `<`, multi-byte runes,
//     astral round-trips) against the standard library as the oracle.
//
// The round-trip oracle only fires when the field name is JSON-key-safe (so its
// marshaled key is the literal `"field"` the extractor searches for) and the
// value is valid UTF-8 (so encoding/json does not silently substitute U+FFFD,
// which would make "recovered == input" false through no fault of the parser).
func FuzzAcPartialJSONStringField(f *testing.F) {
	type seed struct {
		raw, field, value string
	}
	seeds := []seed{
		{`{"text":"hello"}`, "text", "hello"},
		{`{"text":"a\"b"}`, "text", `a"b`},
		{`{"model":"gpt-4o"} trailing junk`, "model", "gpt-4o"},
		{`{"text":"line\nbreak\ttab"}`, "text", "line\nbreak\ttab"},
		{`{"text":"slash\/escaped"}`, "text", "slash/escaped"},
		{`{"text":"unicode é <"}`, "text", "unicode é <"},
		{`{"text":"astral 😀"}`, "text", "astral 😀"},
		{`{"text":"truncated`, "text", "trunc"},
		{`{"other":"x","text":"second"}`, "text", "second"},
		{`no field here`, "text", ""},
		{`{"":"emptykey"}`, "", "emptykey"},
		{`{"text":"bad \u"}`, "text", ""},
		{`{"text":"lonely surrogate \ud800"}`, "text", ""},
	}
	for _, s := range seeds {
		f.Add(s.raw, s.field, s.value)
	}

	f.Fuzz(func(t *testing.T, raw, field, value string) {
		// never-panic + determinism on the raw/field the fuzzer supplied.
		got1, ok1 := partialJSONStringField(raw, field)
		got2, ok2 := partialJSONStringField(raw, field)
		if got1 != got2 || ok1 != ok2 {
			t.Fatalf("partialJSONStringField nondeterministic for raw=%q field=%q: (%q,%v) vs (%q,%v)",
				raw, field, got1, ok1, got2, ok2)
		}
		// The escape decoder is reachable directly from the raw bytes too.
		r1, tail1, e1 := unquoteJSONUnicodeEscape(raw)
		r2, tail2, e2 := unquoteJSONUnicodeEscape(raw)
		if r1 != r2 || tail1 != tail2 || e1 != e2 {
			t.Fatalf("unquoteJSONUnicodeEscape nondeterministic for %q", raw)
		}

		// Round-trip oracle against encoding/json.
		if field == "" || !acJSONKeySafe(field) || !utf8.ValidString(value) {
			return
		}
		encoded, err := json.Marshal(map[string]string{field: value})
		if err != nil {
			t.Fatalf("marshal oracle object: %v", err)
		}
		recovered, ok := partialJSONStringField(string(encoded), field)
		if !ok {
			t.Fatalf("extractor failed to find field %q in valid object %s", field, encoded)
		}
		if recovered != value {
			t.Fatalf("round-trip mismatch for field %q:\n  input    =%q\n  recovered=%q\n  object   =%s",
				field, value, recovered, encoded)
		}
	})
}

// acJSONKeySafe reports whether s marshals as a JSON object key without any escape
// sequences, so the marshaled key is exactly `"s"` — the literal the streaming
// extractor searches for. Only unescaped, non-quote, non-backslash printable
// ASCII qualifies; any character encoding/json would escape (control chars,
// quote, backslash, HTML `<>&`, non-ASCII) disqualifies the oracle.
func acJSONKeySafe(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e {
			return false
		}
		switch c {
		case '"', '\\', '<', '>', '&':
			return false
		}
	}
	return true
}

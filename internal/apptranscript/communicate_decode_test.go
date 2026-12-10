package apptranscript

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
)

// communicateCorpus is the shape space the communicate-argument readers must
// agree on: object and non-object roots, absent/empty/non-string fields,
// case-variant field names, duplicate keys, JSON nulls, and string-valued
// output (the shape NormalizeCommunicateArguments promotes).
var communicateCorpus = []string{
	`{}`, `null`, `[]`, `"x"`, `5`, `true`, ``, `{`, `{"message":"hi"}`,
	`{"message":"  hi  "}`, `{"message":""}`, `{"message":null}`,
	`{"message":5}`, `{"message":{}}`, `{"Message":"yo"}`,
	`{"MESSAGE":"yo","output":{"message":"hi"}}`,
	`{"message":"a","message":"b"}`, `{"output":{"message":"hi"}}`,
	`{"output":null}`, `{"output":"{\"message\":\"hi\"}"}`,
	`{"output":"[]"}`, `{"output":"not json"}`, `{"output":5}`,
	`{"output":{"Message":"hi"}}`, `{"Output":{"message":"hi"}}`,
	`{"Output":"{\"message\":\"hi\"}"}`, `{"output":{"message":5}}`,
	`{"output":{"message":null}}`, `{"output":{"message":"  "}}`,
	`{"message":null,"output":{"message":"hi"}}`,
	`{"message":"","output":{"message":"hi"}}`,
	`{"Message":"yo","output":{"message":"hi"}}`,
	`{"next":true,"output":{"message":"hi"}}`,
	`{"output":"{\"message\":\"hi\",\"Message\":\"yo\"}"}`,
	`{"output":"{\"Message\":\"yo\"}"}`,
	`{"output":{"message":"a\nb"}}`,
	`{"output":"{\"message\":\"a\\nb\"}"}`,
	`{"output":{"message":"\u00e9"}}`,
	`{"output":"{}\"}`, `{"output":"{}"}`,
	`{"message":"x","output":"{\"message\":\"y\"}"}`,
	`{"message":[],"output":"{\"message\":\"y\"}"}`,
	`{"output":{"message":"hi"},"message":true}`,
	`{"message":"a","Message":"b"}`,
	`{"message":"a","MESSAGE":"b"}`,
	`{"message":"a","MESSAGE":5}`,
	`{"next":"quietly","end_turn":true}`,
	`{"unknown":1}`, `{"message":"hi","unknown":1}`,
	// A number outside float64 fails NormalizeCommunicateArguments's value
	// decode, so the readers must fall back to the plain extraction.
	`{"bad":1e400,"message":"hi"}`, `{"bad":1e400}`,
	`{"bad":1e400,"output":"{\"message\":\"hi\"}"}`,
	`{"output":{"message":"hi"},"bad":1e400}`,
	`{"bad":1e400,"next":true}`,
}

// forEachCommunicateShape runs check over the fixed corpus and a deterministic
// structured generator of key/value combinations, the reachable shape space.
func forEachCommunicateShape(t *testing.T, check func(raw string)) {
	t.Helper()
	for _, raw := range communicateCorpus {
		check(raw)
	}
	rng := rand.New(rand.NewSource(1))
	pieces := []string{`{`, `}`, `"message"`, `"output"`, `"Message"`, `"OUTPUT"`, `:`, `,`, `"hi"`, `""`, `null`, `5`, `[]`, `{}`, `"{\"message\":\"hi\"}"`, `true`, ` `}
	for range 20000 {
		var b strings.Builder
		b.WriteString("{")
		for j, n := 0, rng.Intn(9); j < n; j++ {
			if j > 0 {
				b.WriteString(",")
			}
			b.WriteString(pieces[rng.Intn(len(pieces))])
			b.WriteString(":")
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		b.WriteString("}")
		check(b.String())
	}
}

func TestCommunicateMessageFromArgumentsMatchesNormalizedExtraction(t *testing.T) {
	t.Parallel()
	forEachCommunicateShape(t, func(raw string) {
		want := CommunicateMessageFromArguments(NormalizeCommunicateArguments(json.RawMessage(raw)))
		if got := communicateMessageFromArguments(json.RawMessage(raw)); got != want {
			t.Fatalf("communicateMessageFromArguments(%q) = %q, want %q", raw, got, want)
		}
	})
}

// normalizedCommunicateArgumentsWithoutMessage is the retired implementation:
// the key-shape check followed by
// CommunicateMessageFromArguments(NormalizeCommunicateArguments(raw)). It is
// the differential oracle for the one-decode reader.
func normalizedCommunicateArgumentsWithoutMessage(raw json.RawMessage) bool {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return false
	}
	for key := range object {
		switch key {
		case "message", "next", "end_turn", "output", "end_reason":
		default:
			return false
		}
	}
	return CommunicateMessageFromArguments(NormalizeCommunicateArguments(raw)) == ""
}

func TestCommunicateArgumentsWithoutMessageMatchesNormalizedExtraction(t *testing.T) {
	t.Parallel()
	forEachCommunicateShape(t, func(raw string) {
		want := normalizedCommunicateArgumentsWithoutMessage(json.RawMessage(raw))
		if got := CommunicateArgumentsWithoutMessage(json.RawMessage(raw)); got != want {
			t.Fatalf("CommunicateArgumentsWithoutMessage(%q) = %v, want %v", raw, got, want)
		}
	})
}

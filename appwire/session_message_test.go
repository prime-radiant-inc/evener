package appwire

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
)

func TestSessionOperationValidateRefusesProjectWithRef(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		message *SessionMessageRequest
		refused bool
	}{
		{
			name:    "project send naming a receiver",
			message: &SessionMessageRequest{Ref: "local:035Q", Text: "Are you touching the parser?", ToProject: true},
			refused: true,
		},
		{
			name:    "project send naming no receiver",
			message: &SessionMessageRequest{Text: "Are you touching the parser?", ToProject: true},
		},
		{
			name:    "direct send naming a receiver",
			message: &SessionMessageRequest{Ref: "local:035Q", Text: "Are you touching the parser?"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (SessionOperationRequest{Message: tc.message}).Validate()
			if tc.refused {
				assertInvalidParamsWireError(t, err)
				return
			}
			if err != nil {
				t.Fatalf("Validate() failed: %v", err)
			}
		})
	}
}

// The tool result cap keeps the end of a long result, so the receipt's summary
// has to follow its lists on the wire.
func TestSessionProjectReceiptKeepsSummaryAfterLists(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(SessionProjectReceipt{
		Delivered:    []SessionProjectDelivered{{Ref: "local:035K", Delivery: "next_step"}},
		NotDelivered: []SessionProjectNotDelivered{{Ref: "local:035Q", Reason: "that session is archived"}},
		Unknown:      []string{"sfo:035R"},
		Unreachable:  []SessionProjectUnreachable{{Host: "sfo", Reason: "that host has peer messaging off"}},
		Counts:       SessionProjectCounts{Delivered: 1, NotDelivered: 1, Unknown: 1, Unreachable: 1},
		Scope:        SessionCallerScope{Repository: "github.com/prime-radiant-inc/evener"},
		MessageID:    "035Nk",
		KnownRecord:  true,
	})
	if err != nil {
		t.Fatalf("Marshal(): %v", err)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("first token = %v, %v; want an object", tok, err)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("key token: %v", err)
		}
		keys = append(keys, tok.(string))
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			t.Fatalf("value under %q: %v", tok, err)
		}
	}
	want := []string{"delivered", "notDelivered", "unknown", "unreachable", "counts", "scope", "messageId", "knownRecord"}
	if !slices.Equal(keys, want) {
		t.Fatalf("receipt keys = %v, want %v", keys, want)
	}
}

package apphistory

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestContentCursorRejectsMalformedEnvelopes pins the content cursor's
// envelope decode to the strict codec every other cursor envelope already
// uses: unknown fields and malformed wire UTF-8 are stale, not silently
// ignored or normalized.
func TestContentCursorRejectsMalformedEnvelopes(t *testing.T) {
	t.Parallel()
	selection := appwire.ThreadContentSelection(30)
	cursor := contentCursor{
		Selection:      selection.Key(),
		Snapshot:       appwire.SnapshotIdentity{Incarnation: "source", Length: 23},
		Ref:            "local:thread",
		ThreadID:       "thread",
		BootGeneration: "7",
		Epoch:          3,
		Before:         appwire.ThreadItemPosition{Entry: 7, Item: 3, Sub: 2},
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeCursor(cursorPrefix+base64.RawURLEncoding.EncodeToString(raw), selection)
	if err != nil {
		t.Fatalf("canonical cursor rejected: %v", err)
	}
	if decoded != cursor {
		t.Fatalf("decoded cursor = %+v, want %+v", decoded, cursor)
	}
	for name, mangle := range map[string]func(string) string{
		"unknown field": func(raw string) string {
			return raw[:len(raw)-1] + `,"unknown":"value"}`
		},
		"malformed wire UTF-8": func(raw string) string {
			return strings.Replace(raw, `"ref":"local:thread"`, `"ref":"local:`+"\xff"+`"`, 1)
		},
		"trailing second value": func(raw string) string {
			return raw + ` {"selection":"other"}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeCursor(cursorPrefix+base64.RawURLEncoding.EncodeToString([]byte(mangle(string(raw)))), selection)
			if err == nil {
				t.Fatal("malformed cursor accepted")
			}
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.TranscriptItemCursorStale().Code {
				t.Fatalf("malformed cursor rejected with %v, want the stale-cursor error", err)
			}
		})
	}
}

package google

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestExtractDeltaArgFragmentFromTypedDelta pins the byte-faithful fragment
// rules on the typed delta view: a string token without replacement characters
// returns its decoded value, a string carrying raw invalid UTF-8 returns its
// raw bytes whenever the frame held only that JSON value, and a frame with
// trailing bytes keeps the primary decode's replacement-character spelling.
func TestExtractDeltaArgFragmentFromTypedDelta(t *testing.T) {
	t.Parallel()
	rawInvalid := json.RawMessage(`"{\"path\":\"` + "\xff" + `"`)
	decodedInvalid := []byte(`{"path":"` + "\uFFFD")
	rawInvalidBytes := []byte(`{"path":"` + "\xff")
	cases := []struct {
		name     string
		delta    interactionDelta
		rawClean bool
		want     []byte
	}{
		{
			name:     "string token",
			delta:    interactionDelta{Arguments: json.RawMessage(`"{\"a\":1}"`)},
			rawClean: true,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "string token with trailing bytes",
			delta:    interactionDelta{Arguments: json.RawMessage(`"{\"a\":1}"`)},
			rawClean: false,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "invalid utf8 preserved on a clean frame",
			delta:    interactionDelta{Arguments: rawInvalid},
			rawClean: true,
			want:     rawInvalidBytes,
		},
		{
			name:     "invalid utf8 decoded on a frame with trailing bytes",
			delta:    interactionDelta{Arguments: rawInvalid},
			rawClean: false,
			want:     decodedInvalid,
		},
		{
			name:     "partial arguments fallback",
			delta:    interactionDelta{PartialArguments: json.RawMessage(`"{\"b\":2}"`)},
			rawClean: true,
			want:     []byte(`{"b":2}`),
		},
		{
			name:     "null arguments fall back to partial arguments",
			delta:    interactionDelta{Arguments: json.RawMessage(`null`), PartialArguments: json.RawMessage(`"{\"b\":2}"`)},
			rawClean: true,
			want:     []byte(`{"b":2}`),
		},
		{
			name:     "raw object token",
			delta:    interactionDelta{Arguments: json.RawMessage(`{"a":1}`)},
			rawClean: true,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "raw object token with trailing bytes",
			delta:    interactionDelta{Arguments: json.RawMessage(`{"a":1}`)},
			rawClean: false,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "absent arguments",
			delta:    interactionDelta{},
			rawClean: true,
			want:     nil,
		},
		{
			name:     "null arguments",
			delta:    interactionDelta{Arguments: json.RawMessage(`null`)},
			rawClean: true,
			want:     nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extractDeltaArgFragment(tc.delta, tc.rawClean)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("extractDeltaArgFragment = %q (% x), want %q (% x)", got, got, tc.want, tc.want)
			}
		})
	}
}

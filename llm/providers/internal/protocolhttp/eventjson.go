package protocolhttp

import (
	"bytes"
	"encoding/json"
	"io"
)

// DecodeEvent decodes the first JSON value in data into v and reports whether
// the input held only that value (no trailing token). A byte-faithful raw
// capture needs a whole-buffer decode — json.Unmarshal rejects trailing bytes —
// so clean tells a caller whether the same capture would have succeeded on the
// untouched event.
func DecodeEvent(data []byte, v any) (clean bool, err error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return false, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return false, nil
	}
	return true, nil
}

// RawString returns the value of a raw JSON string token, or "" when the token
// is absent, null, or not a JSON string — the value a map[string]any decode
// would have carried for the same field.
func RawString(raw json.RawMessage) string {
	if len(raw) < 2 || raw[0] != '"' {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// RawInt returns the integer value of a raw JSON number token, or 0 when the
// token is absent, null, non-numeric, or non-integral, matching llm.IntFromAny's
// view of a map-decoded value.
func RawInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	if c := raw[0]; c != '-' && (c < '0' || c > '9') {
		return 0
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0
	}
	i, _ := n.Int64()
	return int(i)
}

// RawPresent reports whether a raw field token carries a value. A key mapped to
// JSON null decodes to nil in a map[string]any, so it counts as absent.
func RawPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// DecodeObject decodes data into the map[string]any view a stream decoder
// reads, with numbers kept as json.Number. It returns nil when data is absent,
// null, or not a JSON object. One value is decoded, so a frame with trailing
// bytes keeps the value the streaming decoder has always read from it.
func DecodeObject(data []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil
	}
	return m
}

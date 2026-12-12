//go:build evenerfuzz

package reviewmcp

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// FuzzAnswerDecode checks that arbitrary worker HTTP response bodies never
// panic Answer JSON decoding and that valid refusal-code and result answers
// round-trip their wire fields faithfully.
func FuzzAnswerDecode(f *testing.F) {
	f.Add([]byte(`{"code":-32010,"message":"refused"}`))
	f.Add([]byte(`{"result":{"content":[{"type":"text","text":"ok"}]}}`))
	f.Add([]byte(`{"result":{"isError":true,"content":[{"type":"text","text":"bad"}]}}`))
	f.Add([]byte(`not-json`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var decoded Answer
		if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&decoded); err != nil {
			return
		}
		// Any successfully decoded Answer must re-encode cleanly and preserve
		// its refusal code and IsError classification across a round-trip.
		reencoded, err := json.Marshal(decoded)
		if err != nil {
			t.Fatalf("Marshal(decoded): %v", err)
		}
		var roundtrip Answer
		if err := json.NewDecoder(bytes.NewReader(reencoded)).Decode(&roundtrip); err != nil {
			t.Fatalf("round-trip decode failed: %v", err)
		}
		if roundtrip.Code != decoded.Code || roundtrip.Message != decoded.Message {
			t.Fatalf("refusal drift: got (%d, %q), want (%d, %q)", roundtrip.Code, roundtrip.Message, decoded.Code, decoded.Message)
		}
		if (roundtrip.Result == nil) != (decoded.Result == nil) {
			t.Fatalf("result presence drift: got %v, want %v", roundtrip.Result != nil, decoded.Result != nil)
		}
		if decoded.Result != nil && roundtrip.Result.IsError != decoded.Result.IsError {
			t.Fatalf("IsError drift: got %t, want %t", roundtrip.Result.IsError, decoded.Result.IsError)
		}
		_ = mcp.CallToolResult{}
	})
}

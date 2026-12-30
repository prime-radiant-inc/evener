package apilog

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestEncodedHeaderValueRoundTripsUTF8AndBinaryBytes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		want []byte
	}{
		{name: "UTF-8", want: []byte("visible header value")},
		{name: "binary", want: []byte{'a', 0xff, 0x00, 'b'}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			encoded := EncodeHeaderValue(tt.want)
			data, err := json.Marshal(encoded)
			if err != nil {
				t.Fatal(err)
			}
			var decoded EncodedHeaderValue
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			got, err := DecodeHeaderValue(decoded)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Fatalf("header value = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEncodedHeaderRoundTripsInvalidUTF8Values(t *testing.T) {
	t.Parallel()
	want := EncodedHeader{
		"X-Bytes": {string([]byte{'a', 0xff, 0x00, 'b'}), "second"},
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"X-Bytes":["`)) {
		t.Fatalf("encoded header used lossy JSON strings: %s", data)
	}
	var got EncodedHeader
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("header = %#v, want %#v", got, want)
	}
}

func TestEncodedHeaderValueRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	var value EncodedHeaderValue
	if err := json.Unmarshal([]byte(`{"encoding":"utf8","data":"value","byte_count":5,"future":true}`), &value); err == nil {
		t.Fatal("json.Unmarshal() accepted an unknown encoded header field")
	}
}

// A header value that cannot decode fails the whole header decode, while a
// well-formed value round-trips through the map.
func TestEncodedHeaderRejectsAnUndecodableValue(t *testing.T) {
	t.Parallel()
	var bad EncodedHeader
	if err := json.Unmarshal([]byte(`{"x":[{"encoding":"base64","data":"!!!!","byte_count":4}]}`), &bad); err == nil {
		t.Fatal("an undecodable header value must fail the header decode")
	}
	var ok EncodedHeader
	if err := json.Unmarshal([]byte(`{"x":[{"encoding":"utf8","data":"v","byte_count":1}]}`), &ok); err != nil {
		t.Fatalf("a well-formed header value failed to decode: %v", err)
	}
	if v := ok["x"]; len(v) != 1 || v[0] != "v" {
		t.Fatalf("decoded header = %v, want the round-tripped value", ok)
	}
}

func requireInvalidHeaderValue(t *testing.T, value EncodedHeaderValue) {
	t.Helper()
	if _, err := DecodeHeaderValue(value); err == nil {
		t.Fatalf("DecodeHeaderValue accepted %+v", value)
	}
}

func TestDecodeHeaderValueInvalidUTF8(t *testing.T) {
	t.Parallel()
	requireInvalidHeaderValue(t, EncodedHeaderValue{Encoding: BodyUTF8, Data: "\xff\xfe", ByteCount: 2})
}

func TestDecodeHeaderValueBase64Error(t *testing.T) {
	t.Parallel()
	requireInvalidHeaderValue(t, EncodedHeaderValue{Encoding: BodyBase64, Data: "not-valid-base64!!!", ByteCount: 14})
}

func TestDecodeHeaderValueUnknownEncoding(t *testing.T) {
	t.Parallel()
	requireInvalidHeaderValue(t, EncodedHeaderValue{Encoding: "unknown"})
}

func TestEncodedHeaderUnmarshalJSONNil(t *testing.T) {
	t.Parallel()
	var h EncodedHeader
	if err := h.UnmarshalJSON([]byte("null")); err != nil {
		t.Fatalf("UnmarshalJSON(null): %v", err)
	}
	if h != nil {
		t.Fatal("null should produce nil header")
	}
}

func TestEncodedHeaderUnmarshalJSONDecodeError(t *testing.T) {
	t.Parallel()
	var h EncodedHeader
	// A valid JSON map with an invalid header value (wrong encoding).
	data := []byte(`{"X-Bad":[{"encoding":"bogus","data":"","byte_count":0}]}`)
	if err := h.UnmarshalJSON(data); err == nil {
		t.Fatal("invalid header value should error on UnmarshalJSON")
	}
}

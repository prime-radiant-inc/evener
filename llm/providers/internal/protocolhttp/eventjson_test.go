package protocolhttp

import (
	"encoding/json"
	"testing"
)

func TestDecodeEventReportsTrailingBytes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		data      string
		wantClean bool
		wantErr   bool
		wantType  string
	}{
		{name: "single value", data: `{"type":"a"}`, wantClean: true, wantType: "a"},
		{name: "trailing bytes", data: `{"type":"a"} junk`, wantClean: false, wantType: "a"},
		{name: "second value", data: `{"type":"a"}{"type":"b"}`, wantClean: false, wantType: "a"},
		{name: "invalid", data: `{invalid`, wantErr: true},
		{name: "empty", data: ``, wantErr: true},
		{name: "null value", data: `null`, wantClean: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var v struct {
				Type json.RawMessage `json:"type"`
			}
			clean, err := DecodeEvent([]byte(tc.data), &v)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if clean != tc.wantClean {
				t.Fatalf("clean = %v, want %v", clean, tc.wantClean)
			}
			if got := RawString(v.Type); got != tc.wantType {
				t.Fatalf("type = %q, want %q", got, tc.wantType)
			}
		})
	}
}

func TestRawAccessorsMatchMapDecode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		token   string
		str     string
		integer int
		present bool
	}{
		{name: "string", token: `"hi"`, str: "hi", present: true},
		{name: "escaped string", token: `"a\nb"`, str: "a\nb", present: true},
		{name: "empty string", token: `""`, present: true},
		{name: "invalid utf8 becomes replacement rune", token: "\"\xff\"", str: "\uFFFD", present: true},
		{name: "integer", token: `42`, integer: 42, present: true},
		{name: "negative integer", token: `-7`, integer: -7, present: true},
		{name: "quoted integer", token: `"42"`, str: "42", present: true},
		{name: "fractional", token: `1.5`, present: true},
		{name: "exponent overflow", token: `1e999`, present: true},
		{name: "bool", token: `true`, present: true},
		{name: "object", token: `{}`, present: true},
		{name: "null", token: `null`},
		{name: "absent", token: ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tok := json.RawMessage(tc.token)
			if got := RawString(tok); got != tc.str {
				t.Fatalf("RawString = %q, want %q", got, tc.str)
			}
			if got := RawInt(tok); got != tc.integer {
				t.Fatalf("RawInt = %d, want %d", got, tc.integer)
			}
			if got := RawPresent(tok); got != tc.present {
				t.Fatalf("RawPresent = %v, want %v", got, tc.present)
			}
		})
	}
}

func TestDecodeObjectKeepsNumbersAsJSONNumber(t *testing.T) {
	t.Parallel()
	m := DecodeObject([]byte(`{"n":10,"s":"x"}`))
	if m == nil {
		t.Fatal("DecodeObject returned nil for a JSON object")
	}
	if n, ok := m["n"].(json.Number); !ok || n != "10" {
		t.Fatalf("n = %#v, want json.Number(10)", m["n"])
	}
	if empty := DecodeObject([]byte(`{}`)); empty == nil || len(empty) != 0 {
		t.Fatalf("DecodeObject({}) = %#v, want non-nil empty map", empty)
	}
	if got := DecodeObject([]byte(`null`)); got != nil {
		t.Fatalf("DecodeObject(null) = %#v, want nil", got)
	}
	if got := DecodeObject([]byte(`[1,2]`)); got != nil {
		t.Fatalf("DecodeObject(array) = %#v, want nil", got)
	}
	if got := DecodeObject(nil); got != nil {
		t.Fatalf("DecodeObject(nil) = %#v, want nil", got)
	}
	if got := DecodeObject([]byte(`{"a":1} trailing`)); len(got) != 1 {
		t.Fatalf("DecodeObject with trailing bytes = %#v, want the first value", got)
	}
}

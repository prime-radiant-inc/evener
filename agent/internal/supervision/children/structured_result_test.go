package children

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/llm"
)

const answerSchema = `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`

// A schema may produce the same shape as the default envelope. Clients need
// the capture source to decide whether to unwrap the envelope's data.
func TestDelegateFinishStampsStructuredResultSource(t *testing.T) {
	t.Parallel()
	t.Run("nil packet", func(t *testing.T) {
		CaptureStructuredResult(nil, nil, true, true)
	})
	for _, tc := range []struct {
		name, schema string
		value        any
		present      bool
		source       delegatestore.StructuredResultSource
		want         string
	}{
		{
			name:    "a no-schema capture is the default envelope",
			value:   map[string]any{"message": "Swept.", "data": map[string]any{"rows": 3}, "artifacts": []any{}},
			present: true, source: "default_envelope", want: `{"artifacts":[],"data":{"rows":3},"message":"Swept."}`,
		},
		{
			name: "a schema result is the schema source", schema: answerSchema, value: map[string]any{"answer": "yes"},
			present: true, source: "schema", want: `{"answer":"yes"}`,
		},
		{name: "a packet with no structured result carries no source"},
		{name: "explicit null", schema: `{"type":"null"}`, present: true, source: "schema", want: `null`},
		{
			name: "exact integer", schema: `{"exclusiveMinimum":9007199254740992}`, value: json.Number("9007199254740993"),
			present: true, source: "schema", want: `9007199254740993`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var packet delegatestore.TerminalPacket
			CaptureStructuredResult(&packet, json.RawMessage(tc.schema), tc.value, tc.present)
			if packet.StructuredResultSource != tc.source || string(packet.StructuredResult) != tc.want || packet.StructuredResultReason != "" {
				t.Fatalf("capture = %#v, want %q from %q", packet, tc.want, tc.source)
			}
			valid := packet.StructuredResultValid
			if tc.present && (valid == nil || !*valid) {
				t.Fatal("expected a valid result")
			}
			if !tc.present && valid != nil {
				t.Fatalf("absent result has validity %v", *valid)
			}
		})
	}
}

func TestDelegateResourceRuntime_InvalidStructuredResultIsBoundedAndExplained(t *testing.T) {
	t.Parallel()
	const limit = delegatestore.MaxTerminalStructuredResultBytes
	var atLimit delegatestore.TerminalPacket
	CaptureStructuredResult(&atLimit, nil, strings.Repeat("x", limit-2), true) // Two JSON quotes.
	if len(atLimit.StructuredResult) != limit || atLimit.StructuredResultValid == nil || !*atLimit.StructuredResultValid || atLimit.StructuredResultReason != "" {
		t.Fatalf("capture at byte limit = %d bytes, reason %q", len(atLimit.StructuredResult), atLimit.StructuredResultReason)
	}
	for _, tc := range []struct {
		name, schema string
		value        any
		present      bool
		reason, want string
		source       delegatestore.StructuredResultSource
	}{
		{name: "missing", schema: answerSchema, reason: "schema_result_missing"},
		{name: "unencodable", value: make(chan int), present: true, reason: "schema_capture_failed"},
		{name: "oversized", value: strings.Repeat("x", limit), present: true, reason: "schema_result_too_large"},
		{
			name: "wrong field", schema: answerSchema, value: map[string]any{"wrong": true}, present: true,
			reason: "schema_validation_failed", source: "schema", want: `{"wrong":true}`,
		},
		{
			name: "malformed schema", schema: `{`, value: true, present: true,
			reason: "schema_validation_failed", source: "schema", want: `true`,
		},
		{
			name: "exact minimum", schema: `{"minimum":9007199254740993}`, value: json.Number("9007199254740992"), present: true,
			reason: "schema_validation_failed", source: "schema", want: `9007199254740992`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var packet delegatestore.TerminalPacket
			CaptureStructuredResult(&packet, json.RawMessage(tc.schema), tc.value, tc.present)
			if packet.StructuredResultValid == nil || *packet.StructuredResultValid || packet.StructuredResultReason != tc.reason {
				t.Fatalf("valid = %v, reason = %q, want false and %q", packet.StructuredResultValid, packet.StructuredResultReason, tc.reason)
			}
			if string(packet.StructuredResult) != tc.want || len(packet.StructuredResult) > limit || packet.StructuredResultSource != tc.source {
				t.Fatalf("retained %d bytes from %q, want %q from %q", len(packet.StructuredResult), packet.StructuredResultSource, tc.want, tc.source)
			}
		})
	}
}

func TestJobResultSchemaRejectsUnusableOrUnmetSchemas(t *testing.T) {
	t.Parallel()
	value := map[string]any{"x": 1}
	for _, tc := range []struct {
		name   string
		schema any
	}{
		{name: "unencodable_schema", schema: make(chan int)},
		{name: "unsupported_type", schema: map[string]any{"type": "not-a-real-type"}},
		{name: "value_of_wrong_type", schema: map[string]any{"type": "string"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validateStructuredResult(value, tc.schema); err == nil {
				t.Fatalf("validateStructuredResult accepted %#v against %#v", value, tc.schema)
			}
		})
	}
	if err := validateStructuredResult(value, map[string]any{"type": "object"}); err != nil {
		t.Fatalf("validateStructuredResult rejected a value its schema allows: %v", err)
	}
}

func requiredStringSchema(field string) map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{field: map[string]any{"type": "string"}},
		"required":   []string{field},
	}
}

func TestValidateStructuredResultSchemaValidation(t *testing.T) {
	t.Parallel()
	schema := requiredStringSchema("required_field")
	if err := validateStructuredResult(map[string]any{"required_field": "ok"}, schema); err != nil {
		t.Fatalf("conforming value failed validation: %v", err)
	}
	if err := validateStructuredResult(map[string]any{"wrong": "value"}, schema); err == nil {
		t.Fatal("non-conforming value should fail validation")
	}
}

func TestCovValidateStructuredResultWithAddResource(t *testing.T) {
	t.Parallel()
	schema := requiredStringSchema("name")
	if err := validateStructuredResult(map[string]any{"name": "test"}, schema); err != nil {
		t.Fatalf("valid value should pass: %v", err)
	}
	if err := validateStructuredResult(map[string]any{}, schema); err == nil {
		t.Fatal("missing required field should fail validation")
	}
	var unsupported *json.UnsupportedTypeError
	if err := validateStructuredResultWithAddResource(nil, make(chan int), nil); !errors.As(err, &unsupported) {
		t.Fatalf("channel schema should cause marshal error: %v", err)
	}
	failure := errors.New("addResource failed")
	err := validateStructuredResultWithAddResource(nil, map[string]any{"type": "object"}, func(*jsonschema.Compiler, string, io.Reader) error {
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("addResource error should propagate: %v", err)
	}
}

func TestCovValidateStructuredResultWithAddResource_Panic(t *testing.T) {
	t.Parallel()
	marker := t.Name()
	err := validateStructuredResultWithAddResource(map[string]any{}, map[string]any{"type": "object"}, func(*jsonschema.Compiler, string, io.Reader) error {
		panic(marker)
	})
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("panic should be recovered with its diagnostic: %v", err)
	}
}

func TestValidateStructuredResult_RejectsExternalFileRef(t *testing.T) {
	t.Parallel()

	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}

	cases := []struct {
		name   string
		schema map[string]any
		value  any
	}{
		{
			name:   "root file ref",
			schema: map[string]any{"$ref": "file://" + secret},
			value:  "ok",
		},
		{
			name: "nested property file ref",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x": map[string]any{"$ref": "file://" + secret},
				},
			},
			value: map[string]any{"x": "ok"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateStructuredResult(tc.value, tc.schema)
			if !errors.Is(err, llm.ErrExternalSchemaRef) {
				t.Fatalf("validateStructuredResult() error = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", err)
			}
		})
	}
}

func TestValidateStructuredResult_HonorsPersistedDeepAndLargeSchemas(t *testing.T) {
	t.Parallel()

	t.Run("honors persisted schema over 64 KiB", func(t *testing.T) {
		t.Parallel()
		oversize := map[string]any{
			"type":        "object",
			"description": strings.Repeat("x", llm.MaxUntrustedSchemaBytes),
		}
		if err := validateStructuredResult(map[string]any{}, oversize); err != nil {
			t.Fatalf("validateStructuredResult(>64 KiB persisted schema) error = %v, want nil", err)
		}
	})

	t.Run("honors persisted schema deeper than 16", func(t *testing.T) {
		t.Parallel()
		deep := map[string]any{"type": "string"}
		// 18 nested wrappers (even parity of "not" accepts strings) gives depth > 16.
		for range llm.MaxUntrustedSchemaDepth + 2 {
			deep = map[string]any{"not": deep}
		}
		if err := validateStructuredResult("x", deep); err != nil {
			t.Fatalf("validateStructuredResult(depth > 16 persisted schema) error = %v, want nil", err)
		}
	})

	t.Run("accepts valid local defs schema", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"$defs": map[string]any{
				"name": map[string]any{"type": "string"},
			},
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"$ref": "#/$defs/name"},
			},
			"required": []any{"name"},
		}
		if err := validateStructuredResult(map[string]any{"name": "ok"}, schema); err != nil {
			t.Fatalf("validateStructuredResult(valid local defs) error = %v", err)
		}
	})
}

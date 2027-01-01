package delegatestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

func TestDescriptorAcceptResultSchema(t *testing.T) {
	t.Parallel()
	valid := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"row": map[string]any{"type": "string"},
		},
		"properties": map[string]any{
			"rows": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/row"}},
		},
	}
	validBytes, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal valid schema: %v", err)
	}
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   json.RawMessage
	}{
		{name: "nil schema leaves result unset"},
		{name: "empty schema leaves result unset", schema: map[string]any{}},
		{name: "valid schema stores marshaled bytes", schema: valid, want: validBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var descriptor Descriptor
			if err := descriptor.AcceptResultSchema(tc.schema); err != nil {
				t.Fatalf("AcceptResultSchema: %v", err)
			}
			if tc.want == nil {
				if descriptor.ResultSchema != nil {
					t.Fatalf("ResultSchema = %s, want nil", descriptor.ResultSchema)
				}
				return
			}
			if !bytes.Equal(descriptor.ResultSchema, tc.want) {
				t.Fatalf("ResultSchema = %s, want %s", descriptor.ResultSchema, tc.want)
			}
		})
	}
	secret := filepath.Join(t.TempDir(), "secret.json")
	oversized := strings.Repeat("x", llm.MaxUntrustedSchemaBytes)
	deep := map[string]any{"type": "string"}
	for range llm.MaxUntrustedSchemaDepth + 2 {
		deep = map[string]any{"not": deep}
	}
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   error
		forbid error
	}{
		{
			name: "invalid document rejected before closed compiler",
			schema: map[string]any{
				"type":       "object",
				"$ref":       "file://" + secret,
				"properties": map[string]any{"rows": "array"},
			},
			forbid: llm.ErrExternalSchemaRef,
		},
		{
			name: "oversized document rejected before byte cap",
			schema: map[string]any{
				"type":        "object",
				"description": oversized,
				"properties":  map[string]any{"rows": "array"},
			},
			forbid: llm.ErrSchemaTooLarge,
		},
		{
			name:   "schema exceeds untrusted byte cap",
			schema: map[string]any{"type": "object", "description": oversized},
			want:   llm.ErrSchemaTooLarge,
		},
		{
			name:   "schema exceeds untrusted depth cap",
			schema: deep,
			want:   llm.ErrSchemaTooDeep,
		},
		{
			name: "schema contains external file ref",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"secret": map[string]any{"$ref": "file://" + secret},
				},
			},
			want: llm.ErrExternalSchemaRef,
		},
		{
			name:   "unmarshalable schema rejected",
			schema: map[string]any{"value": func() {}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var descriptor Descriptor
			err := descriptor.AcceptResultSchema(tc.schema)
			if err == nil {
				t.Fatal("AcceptResultSchema succeeded, want error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("AcceptResultSchema error = %v, want errors.Is(%v)", err, tc.want)
			}
			if tc.forbid != nil && errors.Is(err, tc.forbid) {
				t.Fatalf("AcceptResultSchema error = %v, must not match %v", err, tc.forbid)
			}
			if descriptor.ResultSchema != nil {
				t.Fatalf("ResultSchema = %s after rejection, want nil", descriptor.ResultSchema)
			}
		})
	}
}

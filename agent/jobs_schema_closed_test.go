package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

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

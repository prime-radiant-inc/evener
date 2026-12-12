package tool

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

func TestCompileSchema_RejectsExternalFileRef(t *testing.T) {
	t.Parallel()

	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}

	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x": map[string]any{"$ref": "file://" + secret},
		},
	}
	if _, err := compileSchema(params); !errors.Is(err, llm.ErrExternalSchemaRef) {
		t.Fatalf("compileSchema(file ref) error = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", err)
	}
}

func TestCompileSchema_EnforcesRegistrySizeCapAndAllowsDeepMCPSchema(t *testing.T) {
	t.Parallel()

	if llm.MaxRegistrySchemaBytes != MaxToolArgumentBytes {
		t.Fatalf("llm.MaxRegistrySchemaBytes = %d, want MaxToolArgumentBytes (%d)", llm.MaxRegistrySchemaBytes, MaxToolArgumentBytes)
	}

	t.Run("allows 96 KiB depth-20 nested object schema", func(t *testing.T) {
		t.Parallel()
		// 9 nested properties levels + additionalProperties = JSON depth 20.
		inner := map[string]any{
			"type":                 "object",
			"additionalProperties": map[string]any{"type": "string"},
		}
		for range 9 {
			inner = map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n": inner,
				},
			}
		}
		inner["description"] = strings.Repeat("a", 96<<10)

		schema, err := compileSchema(inner)
		if err != nil {
			t.Fatalf("compileSchema(96 KiB depth-20) error = %v", err)
		}
		if err := schema.Validate(map[string]any{}); err != nil {
			t.Fatalf("Validate(empty object) error = %v", err)
		}
	})

	t.Run("rejects schema over 2 MiB", func(t *testing.T) {
		t.Parallel()
		oversize := map[string]any{
			"type":        "object",
			"description": strings.Repeat("x", llm.MaxRegistrySchemaBytes),
		}
		if _, err := compileSchema(oversize); !errors.Is(err, llm.ErrSchemaTooLarge) {
			t.Fatalf("compileSchema(>2 MiB) error = %v, want errors.Is(_, llm.ErrSchemaTooLarge)", err)
		}
	})
}

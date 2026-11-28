package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildNestedNotSchema(depth int) []byte {
	// {"type":"string"} has JSON nesting depth 1; each {"not": ...} wrapper adds 1.
	var b strings.Builder
	for range depth - 1 {
		b.WriteString(`{"not":`)
	}
	b.WriteString(`{"type":"string"}`)
	for range depth - 1 {
		b.WriteByte('}')
	}
	return []byte(b.String())
}

func buildNestedObjectSchema(levels int, minBytes int) []byte {
	// Root object (depth 1) + levels*(properties + n) (2*levels) + inner additionalProperties (+1) = 2*levels + 2.
	// With levels=9, JSON nesting depth is 20.
	var prefix, suffix strings.Builder
	prefix.WriteString(`{"type":"object","description":"`)
	bodyPrefix := `","properties":{"n":`
	var middle strings.Builder
	for range levels - 1 {
		middle.WriteString(`{"type":"object","properties":{"n":`)
	}
	middle.WriteString(`{"type":"object","additionalProperties":{"type":"string"}}`)
	for range levels - 1 {
		middle.WriteString(`}}`)
	}
	suffix.WriteString(`}}`)

	baseLen := prefix.Len() + len(bodyPrefix) + middle.Len() + suffix.Len()
	padLen := max(minBytes-baseLen, 0)
	var out strings.Builder
	out.Grow(baseLen + padLen)
	out.WriteString(prefix.String())
	out.WriteString(strings.Repeat("a", padLen))
	out.WriteString(bodyPrefix)
	out.WriteString(middle.String())
	out.WriteString(suffix.String())
	return []byte(out.String())
}

func buildPaddedObjectSchema(exactBytes int) []byte {
	const prefix = `{"type":"object","description":"`
	const suffix = `"}`
	padLen := exactBytes - len(prefix) - len(suffix)
	return []byte(prefix + strings.Repeat("x", padLen) + suffix)
}

func TestCompileUntrustedJSONSchema_RejectsExternalFileRef(t *testing.T) {
	t.Parallel()

	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.json")

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "existing file ref",
			raw:  fmt.Sprintf(`{"$ref":"file://%s"}`, secret),
		},
		{
			name: "missing file ref fails closed without touching disk",
			raw:  fmt.Sprintf(`{"$ref":"file://%s"}`, missing),
		},
		{
			name: "nested property file ref",
			raw:  fmt.Sprintf(`{"type":"object","properties":{"x":{"$ref":"file://%s"}}}`, secret),
		},
		{
			name: "http ref",
			raw:  `{"$ref":"http://127.0.0.1/schema.json"}`,
		},
		{
			name: "https ref",
			raw:  `{"$ref":"https://example.invalid/schema.json"}`,
		},
		{
			name: "external meta-schema via file url",
			raw:  fmt.Sprintf(`{"$schema":"file://%s","type":"object"}`, secret),
		},
		{
			name: "relative ref resolved against file id",
			raw:  fmt.Sprintf(`{"$id":"file://%s/","type":"object","properties":{"x":{"$ref":"secret.json"}}}`, filepath.Dir(secret)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := CompileUntrustedJSONSchema("urn:test:untrusted", []byte(tc.raw))
			if !errors.Is(err, ErrExternalSchemaRef) {
				t.Fatalf("CompileUntrustedJSONSchema() error = %v, want errors.Is(_, ErrExternalSchemaRef)", err)
			}
		})
	}
}

func TestCompileUntrustedJSONSchema_EnforcesSizeAndDepthCaps(t *testing.T) {
	t.Parallel()

	t.Run("accepts exact 64 KiB schema", func(t *testing.T) {
		t.Parallel()
		raw := buildPaddedObjectSchema(MaxUntrustedSchemaBytes)
		if len(raw) != MaxUntrustedSchemaBytes {
			t.Fatalf("len(raw) = %d, want %d", len(raw), MaxUntrustedSchemaBytes)
		}
		if _, err := CompileUntrustedJSONSchema("urn:test:exact-size", raw); err != nil {
			t.Fatalf("CompileUntrustedJSONSchema(exact 64 KiB) error = %v", err)
		}
	})

	t.Run("rejects over 64 KiB schema", func(t *testing.T) {
		t.Parallel()
		raw := buildPaddedObjectSchema(MaxUntrustedSchemaBytes + 1)
		_, err := CompileUntrustedJSONSchema("urn:test:oversize", raw)
		if !errors.Is(err, ErrSchemaTooLarge) {
			t.Fatalf("CompileUntrustedJSONSchema(>64 KiB) error = %v, want errors.Is(_, ErrSchemaTooLarge)", err)
		}
	})

	t.Run("accepts exact depth 16", func(t *testing.T) {
		t.Parallel()
		raw := buildNestedNotSchema(MaxUntrustedSchemaDepth)
		if _, err := CompileUntrustedJSONSchema("urn:test:depth-16", raw); err != nil {
			t.Fatalf("CompileUntrustedJSONSchema(depth 16) error = %v", err)
		}
	})

	t.Run("rejects object depth 17", func(t *testing.T) {
		t.Parallel()
		raw := buildNestedNotSchema(MaxUntrustedSchemaDepth + 1)
		_, err := CompileUntrustedJSONSchema("urn:test:depth-17", raw)
		if !errors.Is(err, ErrSchemaTooDeep) {
			t.Fatalf("CompileUntrustedJSONSchema(depth 17) error = %v, want errors.Is(_, ErrSchemaTooDeep)", err)
		}
	})

	t.Run("rejects array depth 17", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"enum":` + strings.Repeat("[", MaxUntrustedSchemaDepth) + `1` + strings.Repeat("]", MaxUntrustedSchemaDepth) + `}`)
		_, err := CompileUntrustedJSONSchema("urn:test:array-depth-17", raw)
		if !errors.Is(err, ErrSchemaTooDeep) {
			t.Fatalf("CompileUntrustedJSONSchema(array depth 17) error = %v, want errors.Is(_, ErrSchemaTooDeep)", err)
		}
	})

	t.Run("accepts valid local defs ref and standard draft 2020-12 meta-schema", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"$defs": {
				"label": {"type": "string", "minLength": 1}
			},
			"type": "object",
			"properties": {
				"name": {"$ref": "#/$defs/label"}
			},
			"required": ["name"]
		}`)
		schema, err := CompileUntrustedJSONSchema("urn:test:local-defs", raw)
		if err != nil {
			t.Fatalf("CompileUntrustedJSONSchema(local defs) error = %v", err)
		}
		if err := schema.Validate(map[string]any{"name": "ok"}); err != nil {
			t.Fatalf("Validate(valid) error = %v", err)
		}
		if err := schema.Validate(map[string]any{"name": ""}); err == nil {
			t.Fatal("Validate(empty string) expected error")
		}
	})
}

func TestCompileRegistryJSONSchema_AllowsLargeDeepMCPSchemaAndRejectsFileRef(t *testing.T) {
	t.Parallel()

	t.Run("allows 96 KiB depth-20 nested object schema", func(t *testing.T) {
		t.Parallel()
		raw := buildNestedObjectSchema(9, 96<<10)
		if len(raw) < 96<<10 {
			t.Fatalf("len(raw) = %d, want >= %d", len(raw), 96<<10)
		}
		if err := checkJSONNestingDepth(raw, 20); err != nil {
			t.Fatalf("checkJSONNestingDepth(raw, 20) = %v, want nil", err)
		}
		if err := checkJSONNestingDepth(raw, 19); !errors.Is(err, ErrSchemaTooDeep) {
			t.Fatalf("checkJSONNestingDepth(raw, 19) = %v, want ErrSchemaTooDeep", err)
		}
		schema, err := CompileRegistryJSONSchema("urn:test:mcp-large-deep", raw)
		if err != nil {
			t.Fatalf("CompileRegistryJSONSchema(96 KiB depth-20) error = %v", err)
		}
		if err := schema.Validate(map[string]any{}); err != nil {
			t.Fatalf("Validate(empty object) error = %v", err)
		}
	})

	t.Run("rejects over 2 MiB schema", func(t *testing.T) {
		t.Parallel()
		raw := buildPaddedObjectSchema(MaxRegistrySchemaBytes + 1)
		_, err := CompileRegistryJSONSchema("urn:test:registry-oversize", raw)
		if !errors.Is(err, ErrSchemaTooLarge) {
			t.Fatalf("CompileRegistryJSONSchema(>2 MiB) error = %v, want errors.Is(_, ErrSchemaTooLarge)", err)
		}
	})

	t.Run("rejects file ref", func(t *testing.T) {
		t.Parallel()
		secret := filepath.Join(t.TempDir(), "secret.json")
		if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
			t.Fatalf("write temp schema: %v", err)
		}
		raw := []byte(fmt.Sprintf(`{"type":"object","properties":{"x":{"$ref":"file://%s"}}}`, secret))
		_, err := CompileRegistryJSONSchema("urn:test:registry-file-ref", raw)
		if !errors.Is(err, ErrExternalSchemaRef) {
			t.Fatalf("CompileRegistryJSONSchema(file ref) error = %v, want errors.Is(_, ErrExternalSchemaRef)", err)
		}
	})
}

func TestGenerate_RejectsExternalFileRefInToolSchema(t *testing.T) {
	t.Parallel()

	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}

	if _, err := compileSchemaUnlocked(map[string]any{"$ref": "file://" + secret}); !errors.Is(err, ErrExternalSchemaRef) {
		t.Fatalf("compileSchemaUnlocked(file ref) error = %v, want errors.Is(_, ErrExternalSchemaRef)", err)
	}

	client := NewClient()
	client.Register(&stubAdapter{name: "stub"})
	prompt := "hello"
	_, err := Generate(context.Background(), GenerateOptions{
		Client:   client,
		Provider: "stub",
		Model:    "stub-model",
		Prompt:   &prompt,
		Tools: []Tool{
			{
				Definition: ToolDefinition{
					Name: "probe",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"x": map[string]any{"$ref": "file://" + secret},
						},
					},
				},
				Execute: func(context.Context, any) (any, error) {
					return "ok", nil
				},
			},
		},
	})
	if !errors.Is(err, ErrExternalSchemaRef) {
		t.Fatalf("Generate(file ref tool schema) error = %v, want errors.Is(_, ErrExternalSchemaRef)", err)
	}
}

type stubAdapter struct {
	name string
}

func (s *stubAdapter) Name() string { return s.name }

func (s *stubAdapter) Complete(context.Context, Request) (Response, error) {
	return Response{}, errors.New("unexpected Complete call")
}

func (s *stubAdapter) Stream(context.Context, Request) (Stream, error) {
	return nil, errors.New("unexpected Stream call")
}

func (s *stubAdapter) Close() error { return nil }
